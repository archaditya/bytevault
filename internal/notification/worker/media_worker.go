package worker

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/archaditya/bytevault/internal/ai"
	"github.com/archaditya/bytevault/internal/logger"
	"github.com/archaditya/bytevault/internal/model"
	"github.com/archaditya/bytevault/internal/notification/queue"
	"github.com/archaditya/bytevault/internal/repository"
	"github.com/archaditya/bytevault/internal/security"
	"github.com/archaditya/bytevault/internal/storage"
	"github.com/archaditya/bytevault/internal/textextract"
)

type AdminNotifier interface {
	NotifyAdmins(ctx context.Context, notifType, title, body, actionPath string) error
}

type MediaWorker struct {
	fileRepo       *repository.FileRepository
	userRepo       *repository.UserRepository
	storage        storage.StorageProvider
	queue          *queue.RedisQueue
	malwareScanner security.MalwareScanner
	labeler        *ai.ImageLabeler
	nsfwDetector   *ai.NSFWDetector
	adminNotifier  AdminNotifier
	stopChan       chan struct{}
}

func NewMediaWorker(fileRepo *repository.FileRepository, userRepo *repository.UserRepository, storage storage.StorageProvider, queue *queue.RedisQueue, labeler *ai.ImageLabeler, nsfwDetector *ai.NSFWDetector) *MediaWorker {
	return &MediaWorker{
		fileRepo:       fileRepo,
		userRepo:       userRepo,
		storage:        storage,
		queue:          queue,
		malwareScanner: security.NewDefaultMalwareScanner(),
		labeler:        labeler,
		nsfwDetector:   nsfwDetector,
		stopChan:       make(chan struct{}),
	}
}

func (w *MediaWorker) SetAdminNotifier(an AdminNotifier) {
	w.adminNotifier = an
}

// Start spawns background consumer goroutines listening to Redis QueueMediaProcessing
func (w *MediaWorker) Start(concurrency int) {
	for i := 0; i < concurrency; i++ {
		workerID := i + 1
		go w.runWorker(workerID)
	}
	logger.Log.Info().Int("workers", concurrency).Msg("🚀 Media & Security Workers started")
}

func (w *MediaWorker) Stop() {
	close(w.stopChan)
}

func (w *MediaWorker) runWorker(id int) {
	ctx := context.Background()
	for {
		select {
		case <-w.stopChan:
			return
		default:
			job, err := w.queue.DequeueMediaJob(ctx, 2*time.Second)
			if err != nil || job == nil {
				continue
			}

			fileID, _ := job.Payload["file_id"].(string)
			if fileID == "" {
				continue
			}

			if err := w.ProcessFile(ctx, fileID); err != nil {
				logger.Log.Error().Err(err).Int("worker_id", id).Str("file_id", fileID).Msg("Failed to process file security/thumbnail")
			}
		}
	}
}

// ProcessFile executes 1. Malware Scan -> 2. Thumbnail Generation -> 3. Sets Status READY
func (w *MediaWorker) ProcessFile(ctx context.Context, fileID string) error {
	file, err := w.fileRepo.FindByID(ctx, fileID)
	if err != nil || file == nil {
		return fmt.Errorf("file not found: %s", fileID)
	}

	// 1. Malware & Virus Scanning Stage
	if w.malwareScanner != nil {
		scanStream, err := w.storage.Download(ctx, file.StorageKey)
		if err == nil {
			scanResult, scanErr := w.malwareScanner.ScanStream(ctx, scanStream)
			_ = scanStream.Close()
			if scanErr == nil && scanResult != nil && !scanResult.IsClean {
				_ = w.storage.Delete(ctx, file.StorageKey)
				_ = w.fileRepo.UpdateStatus(ctx, file.ID, "BLOCKED_MALWARE")
				logger.Log.Warn().Str("file_id", file.ID).Str("threat", scanResult.Threat).Msg("🛡️ File blocked by background malware scan")
				return fmt.Errorf("file infected: %s", scanResult.Threat)
			}
		}
	}

	// 2. NSFW Content Scan Stage (BEFORE thumbnails/text extraction to avoid wasted compute)
	// Scans image files for pornography/vulgarity using AI (primary) + heuristic (fallback).
	// BLOCKED_NSFW: delete file + restrict user. FLAGGED_REVIEW: hide from public + notify admin.
	if blocked := w.scanAndModerateNSFW(ctx, file); blocked {
		// File was blocked or flagged — do NOT proceed with thumbnail/text/label pipeline
		return nil
	}

	// 3. Thumbnail Generation Stage
	contentType := strings.ToLower(file.ContentType)
	ext := strings.ToLower(filepath.Ext(file.Filename))

	var thumbnailBytes []byte

	switch {
	case strings.HasPrefix(contentType, "image/") && contentType != "image/svg+xml":
		thumbnailBytes, err = w.processImage(ctx, file)
	case strings.HasPrefix(contentType, "video/") || ext == ".mp4" || ext == ".mov" || ext == ".mkv":
		thumbnailBytes, err = w.processVideo(ctx, file)
	case contentType == "application/pdf" || ext == ".pdf":
		thumbnailBytes, err = w.processPDF(ctx, file)
	case ext == ".pages" || ext == ".key" || ext == ".numbers":
		thumbnailBytes, err = w.processAppleIWork(ctx, file)
	default:
		// Non-visual files (code, JSON, data, archives, audio) use high-fidelity vector icons on the frontend
		thumbnailBytes = nil
		err = nil
	}

	if err != nil {
		logger.Log.Warn().Err(err).Str("file_id", file.ID).Str("content_type", contentType).
			Msg("Thumbnail generation failed; original file remains available")
	}
	if err == nil && len(thumbnailBytes) > 0 {
		thumbnailKey := fmt.Sprintf("user/%s/thumbnails/%s.jpg", file.UserID, file.ID)
		_, uploadErr := w.storage.Upload(ctx, thumbnailKey, bytes.NewReader(thumbnailBytes), int64(len(thumbnailBytes)), "image/jpeg")
		if uploadErr != nil {
			logger.Log.Error().Err(uploadErr).Str("file_id", file.ID).Msg("❌ Failed to upload thumbnail to storage")
		} else {
			_ = w.fileRepo.UpdateThumbnailKey(ctx, file.ID, thumbnailKey)
			logger.Log.Info().Str("file_id", file.ID).Str("thumbnail_key", thumbnailKey).Msg("🖼️ Thumbnail uploaded & updated successfully")
		}
	}

	// 3.5. Text Extraction Stage (for full-text search indexing)
	w.extractAndIndexText(ctx, file)

	// 3.6. AI Image Labeling Stage (Auto-labels objects/scenes in photos for search)
	w.labelAndIndexImage(ctx, file, thumbnailBytes)

	// 4. Mark File Status = 'READY' (Unlocks Access Gate for Users)
	if err := w.fileRepo.UpdateStatus(ctx, file.ID, "READY"); err != nil {
		return fmt.Errorf("failed to update status to READY: %w", err)
	}

	logger.Log.Info().Str("file_id", file.ID).Msg("✅ File passed security scan & thumbnailing -> Marked READY")
	return nil
}

// scanAndModerateNSFW runs NSFW detection on image files and applies moderation actions.
// Returns true if the file was blocked or flagged (caller should stop pipeline), false if safe.
// Pipeline position: Step 2 — runs BEFORE thumbnails/text extraction to avoid wasted compute.
func (w *MediaWorker) scanAndModerateNSFW(ctx context.Context, file *model.File) bool {
	if w.nsfwDetector == nil || !w.nsfwDetector.IsEnabled() {
		return false
	}

	// Only scan image files
	ext := strings.ToLower(filepath.Ext(file.Filename))
	isImg := strings.HasPrefix(file.ContentType, "image/") || ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" || ext == ".avif" || ext == ".bmp" || ext == ".gif"
	if !isImg {
		return false
	}

	// Download image bytes for NSFW analysis
	stream, err := w.storage.Download(ctx, file.StorageKey)
	if err != nil {
		logger.Log.Warn().Err(err).Str("file_id", file.ID).Msg("⚠️ Failed to download image for NSFW scan, skipping")
		return false
	}
	imgData, err := io.ReadAll(io.LimitReader(stream, 4*1024*1024)) // Limit to 4MB
	_ = stream.Close()
	if err != nil {
		logger.Log.Warn().Err(err).Str("file_id", file.ID).Msg("⚠️ Failed to read image bytes for NSFW scan, skipping")
		return false
	}

	result := w.nsfwDetector.DetectNSFW(ctx, imgData)

	// Store NSFW score regardless of outcome (for audit trail)
	_ = w.fileRepo.UpdateNSFWScore(ctx, file.ID, result.Score)

	const blockThreshold = 0.85 // High confidence → auto-block
	const flagThreshold = 0.55  // Medium confidence → flag for admin review

	// --- HIGH CONFIDENCE NSFW: Auto-block ---
	if result.Score >= blockThreshold {
		logger.Log.Warn().
			Str("file_id", file.ID).
			Str("user_id", file.UserID).
			Float64("score", result.Score).
			Str("method", result.Method).
			Msg("🚫 NSFW content BLOCKED — deleting file and applying user restriction")

		// Delete the file from storage
		_ = w.storage.Delete(ctx, file.StorageKey)
		_ = w.fileRepo.UpdateStatus(ctx, file.ID, "BLOCKED_NSFW")

		// Apply strike and escalation
		w.applyNSFWStrike(ctx, file.UserID)
		return true
	}

	// --- MEDIUM CONFIDENCE: Flag for admin review ---
	// Note: Only verified AI models (e.g. HuggingFace) can flag and hide files.
	// The fallback heuristic (go-nude) only checks skin-color pixel thresholds and
	// produces high false-positives on normal portraits, faces, and lighting.
	if result.Score >= flagThreshold && result.Method != "heuristic" {
		logger.Log.Warn().
			Str("file_id", file.ID).
			Str("user_id", file.UserID).
			Float64("score", result.Score).
			Str("method", result.Method).
			Msg("⚠️ NSFW content FLAGGED for admin review")

		_ = w.fileRepo.UpdateStatus(ctx, file.ID, "FLAGGED_REVIEW")
		if w.adminNotifier != nil {
			go func(fName string, sc float64) {
				_ = w.adminNotifier.NotifyAdmins(
					context.Background(),
					"admin.nsfw_flagged",
					"File Flagged by AI for Review",
					fmt.Sprintf("File '%s' was flagged with NSFW score %.0f%%", fName, sc*100),
					"/admin/moderation?tab=flagged",
				)
			}(file.Filename, result.Score)
		}
		return true
	}

	// --- SAFE: Continue pipeline ---
	logger.Log.Debug().
		Str("file_id", file.ID).
		Float64("score", result.Score).
		Str("method", result.Method).
		Msg("✅ NSFW scan passed — content is safe")
	return false
}

// applyNSFWStrike increments the user's strike count and applies escalating restrictions.
// Strike 1: Warning only | Strike 2: 24h restriction | Strike 3: 7d restriction | Strike 4+: Permanent
func (w *MediaWorker) applyNSFWStrike(ctx context.Context, userID string) {
	strikes, err := w.userRepo.IncrementNSFWStrikes(ctx, userID)
	if err != nil {
		logger.Log.Error().Err(err).Str("user_id", userID).Msg("❌ Failed to increment NSFW strikes")
		return
	}

	switch {
	case strikes == 1:
		// Warning only — no restriction
		logger.Log.Info().Str("user_id", userID).Int("strikes", strikes).Msg("⚠️ NSFW Strike 1: Warning issued to user")

	case strikes == 2:
		// 24-hour restriction
		until := time.Now().Add(24 * time.Hour)
		reason := "NSFW content violation (Strike 2/4) — 24 hour restriction"
		_ = w.userRepo.RestrictUser(ctx, userID, &until, reason)
		logger.Log.Warn().Str("user_id", userID).Int("strikes", strikes).Time("until", until).Msg("🔒 NSFW Strike 2: 24h account restriction applied")

	case strikes == 3:
		// 7-day restriction
		until := time.Now().Add(7 * 24 * time.Hour)
		reason := "NSFW content violation (Strike 3/4) — 7 day restriction"
		_ = w.userRepo.RestrictUser(ctx, userID, &until, reason)
		logger.Log.Warn().Str("user_id", userID).Int("strikes", strikes).Time("until", until).Msg("🔒 NSFW Strike 3: 7-day account restriction applied")

	default:
		// Permanent restriction (year 9999 = effectively permanent, admin must review)
		until := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
		reason := fmt.Sprintf("NSFW content violation (Strike %d) — permanent restriction pending admin review", strikes)
		_ = w.userRepo.RestrictUser(ctx, userID, &until, reason)
		logger.Log.Error().Str("user_id", userID).Int("strikes", strikes).Msg("⛔ NSFW Strike 4+: PERMANENT account restriction — requires admin review")
	}
}

// labelAndIndexImage classifies image files using AI (Google Vision / Cloudflare Workers AI)
// and stores the resulting labels in tags + content_text for fast search indexing.
func (w *MediaWorker) labelAndIndexImage(ctx context.Context, file *model.File, thumbnailBytes []byte) {
	if w.labeler == nil || !w.labeler.IsEnabled() {
		return
	}

	ext := strings.ToLower(filepath.Ext(file.Filename))
	isImg := strings.HasPrefix(file.ContentType, "image/") || ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" || ext == ".avif" || ext == ".bmp"
	if !isImg {
		return
	}

	// Use thumbnailBytes if available (faster, smaller payload for AI API) or download
	var imgData []byte
	if len(thumbnailBytes) > 0 {
		imgData = thumbnailBytes
	} else {
		stream, err := w.storage.Download(ctx, file.StorageKey)
		if err != nil {
			logger.Log.Warn().Err(err).Str("file_id", file.ID).Msg("⚠️ Failed to download image for AI labeling")
			return
		}
		imgData, err = io.ReadAll(io.LimitReader(stream, 4*1024*1024)) // Limit to 4MB
		_ = stream.Close()
		if err != nil {
			logger.Log.Warn().Err(err).Str("file_id", file.ID).Msg("⚠️ Failed to read image bytes for AI labeling")
			return
		}
	}

	labels := w.labeler.LabelImage(ctx, imgData)
	if len(labels) == 0 {
		return
	}

	// Merge with existing file tags if any
	existingTagsMap := make(map[string]bool)
	for _, t := range file.Tags {
		existingTagsMap[strings.ToLower(t)] = true
	}
	mergedTags := append([]string{}, file.Tags...)
	for _, l := range labels {
		clean := strings.TrimSpace(strings.ToLower(l))
		if clean != "" && !existingTagsMap[clean] {
			existingTagsMap[clean] = true
			mergedTags = append(mergedTags, clean)
		}
	}

	// Update tags in DB (fires DB trigger to update search_vector)
	if err := w.fileRepo.UpdateTags(ctx, file.ID, mergedTags); err != nil {
		logger.Log.Error().Err(err).Str("file_id", file.ID).Msg("❌ Failed to update file tags with AI labels")
	}

	// Also append to content_text for deep FTS indexing
	labelsText := fmt.Sprintf("[AI Labels] %s", strings.Join(labels, " "))
	if err := w.fileRepo.AppendToContentText(ctx, file.ID, labelsText); err != nil {
		logger.Log.Error().Err(err).Str("file_id", file.ID).Msg("❌ Failed to append AI labels to content_text")
	}

	logger.Log.Info().
		Str("file_id", file.ID).
		Strs("labels", labels).
		Msg("🏷️ AI image labeling completed and indexed")
}

// extractAndIndexText downloads the file from storage, extracts searchable text content,
// and stores it in the database for PostgreSQL full-text search indexing.
// Supports PDF (via pdftotext), DOCX (ZIP/XML parsing), and plain text formats.
// Errors are non-fatal — the file will still become READY even if extraction fails.
func (w *MediaWorker) extractAndIndexText(ctx context.Context, file *model.File) {
	extractedText, extractErr := w.extractTextFromStorage(ctx, file)
	if extractErr != nil {
		logger.Log.Warn().Err(extractErr).Str("file_id", file.ID).Msg("⚠️ Text extraction failed (non-fatal)")
		return
	}

	if extractedText == "" {
		return // No extractable text (image, video, archive, etc.)
	}

	if err := w.fileRepo.UpdateContentText(ctx, file.ID, extractedText); err != nil {
		logger.Log.Error().Err(err).Str("file_id", file.ID).Msg("❌ Failed to store extracted text in DB")
		return
	}

	// Log a preview of extracted text (first 80 chars) for debugging
	preview := extractedText
	if len(preview) > 80 {
		preview = preview[:80] + "..."
	}
	logger.Log.Info().
		Str("file_id", file.ID).
		Int("text_bytes", len(extractedText)).
		Str("preview", preview).
		Msg("🔍 Text extracted and indexed for full-text search")
}

// extractTextFromStorage downloads the file to a temp location and runs text extraction.
// Returns the extracted text or empty string for unsupported formats.
func (w *MediaWorker) extractTextFromStorage(ctx context.Context, file *model.File) (string, error) {
	stream, err := w.storage.Download(ctx, file.StorageKey)
	if err != nil {
		return "", fmt.Errorf("failed to download file for text extraction: %w", err)
	}
	defer stream.Close()

	// Write to temp file (needed for PDF/DOCX which require random access)
	tmpDir := os.TempDir()
	tmpPath := filepath.Join(tmpDir, fmt.Sprintf("textextract_%s%s", file.ID, filepath.Ext(file.Filename)))

	tmpFile, err := os.Create(tmpPath)
	if err != nil {
		return "", fmt.Errorf("failed to create temp file for extraction: %w", err)
	}
	if _, err := io.Copy(tmpFile, stream); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return "", fmt.Errorf("failed to write temp file for extraction: %w", err)
	}
	tmpFile.Close()
	defer os.Remove(tmpPath)

	return textextract.ExtractFromFile(tmpPath, file.ContentType, file.Filename)
}

// 1. Image Handler (Go native image packages)
func (w *MediaWorker) processImage(ctx context.Context, file *model.File) ([]byte, error) {
	stream, err := w.storage.Download(ctx, file.StorageKey)
	if err != nil {
		return nil, fmt.Errorf("failed to download image: %w", err)
	}
	defer stream.Close()

	var srcImg image.Image
	switch file.ContentType {
	case "image/jpeg", "image/jpg":
		srcImg, err = jpeg.Decode(stream)
	case "image/png":
		srcImg, err = png.Decode(stream)
	default:
		srcImg, _, err = image.Decode(stream)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to decode image: %w", err)
	}

	return resizeImageToJPEG(srcImg, 300)
}

// 2. Video Handler (FFmpeg subprocess extraction with format allowlist, timeout & protocol isolation)
func (w *MediaWorker) processVideo(ctx context.Context, file *model.File) ([]byte, error) {
	ext := strings.ToLower(filepath.Ext(file.Filename))
	validVideoExts := map[string]bool{".mp4": true, ".mov": true, ".webm": true, ".mkv": true, ".avi": true}
	if !validVideoExts[ext] {
		return generateDocumentPoster(ext), nil
	}

	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		logger.Log.Warn().Str("file_id", file.ID).Msg("FFmpeg not found. Using fallback poster for video thumbnail.")
		return generateDocumentPoster(ext), nil
	}

	stream, err := w.storage.Download(ctx, file.StorageKey)
	if err != nil {
		return nil, fmt.Errorf("failed to download video stream: %w", err)
	}
	defer stream.Close()

	tmpDir := os.TempDir()
	tmpInput := filepath.Join(tmpDir, fmt.Sprintf("vid_in_%s%s", file.ID, ext))
	tmpOutput := filepath.Join(tmpDir, fmt.Sprintf("vid_out_%s.jpg", file.ID))

	outFile, err := os.Create(tmpInput)
	if err != nil {
		return nil, err
	}
	// For large video files (>30MB), cap download to first 25MB to extract poster frame
	// Fast-start MP4/MOV headers and initial keyframes reside in first 5-15MB.
	var reader io.Reader = stream
	if file.FileSize > 30*1024*1024 {
		reader = io.LimitReader(stream, 25*1024*1024)
	}
	_, _ = io.Copy(outFile, reader)
	_ = outFile.Close()

	defer os.Remove(tmpInput)
	defer os.Remove(tmpOutput)

	// Security: Verify file is not a disguised HLS playlist (#EXTM3U) or text script attempting LFI/SSRF
	headerCheck, err := os.Open(tmpInput)
	if err == nil {
		buf := make([]byte, 512)
		n, _ := headerCheck.Read(buf)
		_ = headerCheck.Close()
		contentPrefix := strings.ToUpper(string(buf[:n]))
		if strings.Contains(contentPrefix, "#EXTM3U") || strings.Contains(contentPrefix, "#EXT-X-") {
			logger.Log.Warn().Str("file_id", file.ID).Msg("Rejected disguised HLS playlist video input. Using fallback poster.")
			return generateDocumentPoster(ext), nil
		}
	}

	// Bounded execution: max 15 seconds to prevent hung processes or CPU exhaustion
	timeoutCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Determine explicit demuxer format based on extension to block demuxer confusion / HLS playlist parsing
	var demuxerFormat string
	switch ext {
	case ".mp4", ".m4v", ".mov":
		demuxerFormat = "mov,mp4,m4a,3gp,3g2,mj2"
	case ".mkv", ".webm":
		demuxerFormat = "matroska,webm"
	case ".avi":
		demuxerFormat = "avi"
	}

	ffmpegArgs := []string{
		"-nostdin",
		"-y",
		"-protocol_whitelist", "file,crypto,data",
	}
	if demuxerFormat != "" {
		ffmpegArgs = append(ffmpegArgs, "-f", demuxerFormat)
	}
	ffmpegArgs = append(ffmpegArgs,
		"-ss", "00:00:01",
		"-i", tmpInput,
		"-frames:v", "1",
		"-vf", "scale=300:-1",
		tmpOutput,
	)

	cmd := exec.CommandContext(timeoutCtx, ffmpegPath, ffmpegArgs...)

	if err := cmd.Run(); err != nil {
		logger.Log.Warn().Err(err).Str("file_id", file.ID).Msg("FFmpeg frame extraction failed. Using fallback poster.")
		return generateDocumentPoster(ext), nil
	}

	data, err := os.ReadFile(tmpOutput)
	if err != nil || len(data) == 0 {
		return generateDocumentPoster(ext), nil
	}
	return data, nil
}

// 3. PDF Handler (pdftoppm Poppler subprocess rendering with timeout & scale bound)
func (w *MediaWorker) processPDF(ctx context.Context, file *model.File) ([]byte, error) {
	pdftoppmPath, err := exec.LookPath("pdftoppm")
	if err != nil {
		logger.Log.Warn().Str("file_id", file.ID).Msg("pdftoppm not found. Using fallback poster for PDF thumbnail.")
		return generateDocumentPoster(".pdf"), nil
	}

	stream, err := w.storage.Download(ctx, file.StorageKey)
	if err != nil {
		return nil, fmt.Errorf("failed to download PDF stream: %w", err)
	}
	defer stream.Close()

	tmpDir, err := os.MkdirTemp("", "bytevault-pdf-")
	if err != nil {
		return nil, fmt.Errorf("create PDF working directory: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	tmpInput := filepath.Join(tmpDir, "input.pdf")
	tmpOutPrefix := filepath.Join(tmpDir, "preview")

	outFile, err := os.Create(tmpInput)
	if err != nil {
		return nil, err
	}
	// PDF cross-reference tables and trailers can be at the end of the file.
	// Unlike fast-start video, a truncated prefix is not a complete PDF input.
	prefix := &boundedBuffer{limit: 1024}
	inputBytes, copyErr := io.Copy(outFile, io.TeeReader(stream, prefix))
	closeErr := outFile.Close()
	if copyErr != nil {
		return nil, fmt.Errorf("copy PDF input: %w", copyErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close PDF input: %w", closeErr)
	}

	// Bounded execution: max 15 seconds
	timeoutCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// -scale-to 1024 caps rendering dimensions to guard against memory exhaustion (decompression bombs)
	cmd := exec.CommandContext(timeoutCtx, pdftoppmPath,
		"-jpeg",
		"-singlefile",
		"-scale-to", "1024",
		"-r", "150",
		"-f", "1",
		"-l", "1",
		tmpInput,
		tmpOutPrefix,
	)
	stderr := &boundedBuffer{limit: 4096}
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		logger.Log.Warn().Err(err).Str("file_id", file.ID).
			Str("storage_provider", file.StorageProvider).
			Int64("input_bytes", inputBytes).Int64("declared_bytes", file.FileSize).
			Bool("pdf_header_present", bytes.Contains(prefix.data, []byte("%PDF-"))).
			Bool("timed_out", timeoutCtx.Err() == context.DeadlineExceeded).
			Bool("stderr_truncated", stderr.truncated).
			Str("renderer_stderr", strings.ToValidUTF8(string(stderr.data), "?")).
			Msg("pdftoppm rendering failed. Using fallback poster.")
		return generateDocumentPoster(".pdf"), nil
	}

	// -singlefile avoids page-number suffixes, including zero-padded numbers
	// emitted for PDFs with many pages.
	renderedFile := tmpOutPrefix + ".jpg"
	data, err := os.ReadFile(renderedFile)
	if err != nil || len(data) == 0 {
		logger.Log.Warn().Err(err).Str("file_id", file.ID).Msg("PDF renderer produced no readable thumbnail. Using fallback poster.")
		return generateDocumentPoster(".pdf"), nil
	}
	if _, err := jpeg.DecodeConfig(bytes.NewReader(data)); err != nil {
		logger.Log.Warn().Err(err).Str("file_id", file.ID).Msg("PDF renderer produced an invalid JPEG. Using fallback poster.")
		return generateDocumentPoster(".pdf"), nil
	}
	logger.Log.Info().Str("file_id", file.ID).Int64("input_bytes", inputBytes).
		Int("thumbnail_bytes", len(data)).Msg("PDF first-page thumbnail rendered successfully")
	return data, nil
}

// 4. Apple iWork Handler (Extracts embedded QuickLook/Thumbnail.jpg directly from ZIP container in-memory)
func (w *MediaWorker) processAppleIWork(ctx context.Context, file *model.File) ([]byte, error) {
	stream, err := w.storage.Download(ctx, file.StorageKey)
	if err != nil {
		return nil, fmt.Errorf("failed to download apple iwork file: %w", err)
	}
	defer stream.Close()

	// Limit to max 30MB in-memory to prevent unbounded disk/memory usage on gigantic archives
	const maxIWorkRead = 30 * 1024 * 1024
	buf, err := io.ReadAll(io.LimitReader(stream, maxIWorkRead))
	if err != nil {
		return nil, fmt.Errorf("failed to read apple iwork archive stream: %w", err)
	}

	readerAt := bytes.NewReader(buf)
	r, err := zip.NewReader(readerAt, int64(len(buf)))
	if err != nil {
		return nil, fmt.Errorf("failed to open apple iwork zip archive: %w", err)
	}

	for _, f := range r.File {
		if strings.EqualFold(f.Name, "QuickLook/Thumbnail.jpg") || strings.EqualFold(f.Name, "preview.jpg") {
			rc, err := f.Open()
			if err != nil {
				continue
			}
			// Cap thumbnail extraction to max 5MB
			data, err := io.ReadAll(io.LimitReader(rc, 5*1024*1024))
			rc.Close()
			if err == nil && len(data) > 0 {
				return data, nil
			}
		}
	}
	return nil, nil
}

func resizeImageToJPEG(srcImg image.Image, maxDim int) ([]byte, error) {
	bounds := srcImg.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()

	targetW, targetH := width, height
	if width > maxDim || height > maxDim {
		if width > height {
			targetW = maxDim
			targetH = (height * maxDim) / width
		} else {
			targetH = maxDim
			targetW = (width * maxDim) / height
		}
	}

	dstImg := image.NewRGBA(image.Rect(0, 0, targetW, targetH))
	for y := 0; y < targetH; y++ {
		for x := 0; x < targetW; x++ {
			srcX := (x * width) / targetW
			srcY := (y * height) / targetH
			dstImg.Set(x, y, srcImg.At(bounds.Min.X+srcX, bounds.Min.Y+srcY))
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dstImg, &jpeg.Options{Quality: 75}); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// generateDocumentPoster creates a branded 300x300 placeholder thumbnail for non-image files.
// Uses a color-coded background based on file extension with the extension label centered.
func generateDocumentPoster(ext string) []byte {
	ext = strings.ToLower(strings.TrimPrefix(ext, "."))
	if ext == "" {
		ext = "FILE"
	} else {
		ext = strings.ToUpper(ext)
	}

	// Color palette based on file category
	var bgR, bgG, bgB uint8
	switch ext {
	case "MP4", "MOV", "MKV", "WEBM", "AVI":
		bgR, bgG, bgB = 139, 92, 246 // Purple for video
	case "PDF":
		bgR, bgG, bgB = 239, 68, 68 // Red for PDF
	case "DOC", "DOCX":
		bgR, bgG, bgB = 59, 130, 246 // Blue for Word
	case "XLS", "XLSX", "CSV":
		bgR, bgG, bgB = 34, 197, 94 // Green for spreadsheets
	case "PPT", "PPTX":
		bgR, bgG, bgB = 249, 115, 22 // Orange for presentations
	case "TXT", "MD":
		bgR, bgG, bgB = 107, 114, 128 // Gray for text
	case "ZIP", "RAR", "7Z", "TAR":
		bgR, bgG, bgB = 168, 85, 247 // Violet for archives
	default:
		bgR, bgG, bgB = 75, 85, 99 // Neutral gray
	}

	width, height := 300, 300
	img := image.NewRGBA(image.Rect(0, 0, width, height))

	// Fill background
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, colorRGBA(bgR, bgG, bgB, 255))
		}
	}

	// JPEG has no alpha channel. Blend the card into the opaque background
	// instead of storing non-premultiplied white with a low RGBA alpha value.
	cardColor := colorRGBA(
		uint8((uint16(bgR)*215+255*40)/255),
		uint8((uint16(bgG)*215+255*40)/255),
		uint8((uint16(bgB)*215+255*40)/255), 255)
	// Draw a centered lighter rectangle as a "document card" effect (80x100 centered)
	cardLeft, cardTop := 110, 80
	cardRight, cardBottom := 190, 220
	for y := cardTop; y < cardBottom; y++ {
		for x := cardLeft; x < cardRight; x++ {
			img.SetRGBA(x, y, cardColor)
		}
	}

	// Draw extension text as pixel blocks (simple 5x7 bitmap font for up to 4 chars)
	drawExtLabel(img, ext, width, height)

	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}

func colorRGBA(r, g, b, a uint8) color.RGBA {
	return color.RGBA{R: r, G: g, B: b, A: a}
}

// drawExtLabel renders a simple pixel-font extension label centered on the image
func drawExtLabel(img *image.RGBA, label string, imgW, imgH int) {
	// Simple 5x7 bitmap font for A-Z, 0-9
	glyphs := map[byte][7]uint8{
		'A': {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
		'B': {0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
		'C': {0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E},
		'D': {0x1E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x1E},
		'E': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
		'F': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
		'G': {0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0E},
		'H': {0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
		'I': {0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
		'J': {0x07, 0x02, 0x02, 0x02, 0x02, 0x12, 0x0C},
		'K': {0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11},
		'L': {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
		'M': {0x11, 0x1B, 0x15, 0x11, 0x11, 0x11, 0x11},
		'N': {0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
		'O': {0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
		'P': {0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
		'Q': {0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D},
		'R': {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
		'S': {0x0E, 0x11, 0x10, 0x0E, 0x01, 0x11, 0x0E},
		'T': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
		'U': {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
		'V': {0x11, 0x11, 0x11, 0x11, 0x0A, 0x0A, 0x04},
		'W': {0x11, 0x11, 0x11, 0x11, 0x15, 0x1B, 0x11},
		'X': {0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11},
		'Y': {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
		'Z': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F},
		'0': {0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E},
		'1': {0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E},
		'2': {0x0E, 0x11, 0x01, 0x06, 0x08, 0x10, 0x1F},
		'3': {0x0E, 0x11, 0x01, 0x06, 0x01, 0x11, 0x0E},
		'4': {0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02},
		'5': {0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
		'6': {0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E},
		'7': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
		'8': {0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E},
		'9': {0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C},
	}

	scale := 4
	charW := 5 * scale
	charH := 7 * scale
	gap := 2 * scale

	if len(label) > 4 {
		label = label[:4]
	}

	totalW := len(label)*charW + (len(label)-1)*gap
	startX := (imgW - totalW) / 2
	startY := (imgH - charH) / 2

	for ci, ch := range label {
		glyph, ok := glyphs[byte(ch)]
		if !ok {
			continue
		}
		ox := startX + ci*(charW+gap)
		for row := 0; row < 7; row++ {
			for col := 0; col < 5; col++ {
				if glyph[row]&(1<<uint(4-col)) != 0 {
					for dy := 0; dy < scale; dy++ {
						for dx := 0; dx < scale; dx++ {
							px := ox + col*scale + dx
							py := startY + row*scale + dy
							if px >= 0 && px < imgW && py >= 0 && py < imgH {
								img.SetRGBA(px, py, colorRGBA(255, 255, 255, 255))
							}
						}
					}
				}
			}
		}
	}
}
