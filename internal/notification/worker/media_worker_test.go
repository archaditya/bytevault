package worker

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/archaditya/bytevault/internal/model"
)

func TestDocumentPosterPDFLabelContrast(t *testing.T) {
	img, err := jpeg.Decode(bytes.NewReader(generateDocumentPoster(".pdf")))
	if err != nil {
		t.Fatal(err)
	}
	// A translucent white card must be blended before JPEG encoding; previously
	// its invalid RGBA pixels became a solid white block hiding the white label.
	r, g, b, _ := img.At(120, 100).RGBA()
	if r < 200*257 || g > 160*257 || b > 160*257 {
		t.Fatalf("PDF card lost its red background: RGB(%d,%d,%d)", r/257, g/257, b/257)
	}
	whitePixels := 0
	for y := 130; y < 172; y++ {
		for x := 100; x < 200; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			if r > 220*257 && g > 220*257 && b > 220*257 {
				whitePixels++
			}
		}
	}
	if whitePixels < 20 {
		t.Fatal("PDF extension label is not visible")
	}
}

func TestMediaWorkerPDFRealRenderer(t *testing.T) {
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		t.Skip("Poppler pdftoppm is required for real PDF rendering tests")
	}
	for _, tc := range []struct {
		name           string
		pages, padding int
	}{
		{"single-page", 1, 0},
		{"12-pages", 12, 0},
		{"101-pages", 101, 0},
		{"content-after-31MB", 1, 31 * 1024 * 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pdf := testPDFDocument(tc.pages, tc.padding)
			w := &MediaWorker{storage: &mockWorkerStorage{content: pdf}}
			data, err := w.processPDF(context.Background(), &model.File{
				ID: tc.name, Filename: "document.pdf", StorageKey: "document.pdf", FileSize: int64(len(pdf)),
			})
			if err != nil {
				t.Fatal(err)
			}
			img, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if img.Bounds().Dx() != 1024 {
				t.Fatalf("expected rendered first page, got dimensions %v (possibly fallback)", img.Bounds())
			}
			r, g, b, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()/2).RGBA()
			if b <= r || b <= g {
				t.Fatalf("missing blue first-page content: RGB(%d,%d,%d)", r/257, g/257, b/257)
			}
		})
	}
}

// A valid PDF with a blue first-page rectangle and optional padding before its
// content object. Large-file tests require the trailer/content beyond 25 MB.
func testPDFDocument(pages, padding int) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	contentID := pages + 3
	offsets := make([]int, contentID+1)
	object := func(id int, body string) {
		offsets[id] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", id, body)
	}
	object(1, "<< /Type /Catalog /Pages 2 0 R >>")
	var kids strings.Builder
	for i := 0; i < pages; i++ {
		fmt.Fprintf(&kids, "%d 0 R ", i+3)
	}
	object(2, fmt.Sprintf("<< /Type /Pages /Count %d /Kids [%s] >>", pages, kids.String()))
	for i := 0; i < pages; i++ {
		object(i+3, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 120] /Resources << >> /Contents %d 0 R >>", contentID))
	}
	for buf.Len() < padding {
		buf.WriteString("%" + strings.Repeat("p", 1022) + "\n")
	}
	content := "0.1 0.4 0.8 rg 20 20 120 80 re f\n"
	object(contentID, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(content), content))
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), xref)
	return buf.Bytes()
}

type mockWorkerStorage struct {
	content []byte
}

func (m *mockWorkerStorage) Upload(ctx context.Context, storageKey string, content io.Reader, size int64, contentType string) (string, error) {
	return storageKey, nil
}
func (m *mockWorkerStorage) Download(ctx context.Context, storageKey string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m.content)), nil
}
func (m *mockWorkerStorage) Delete(ctx context.Context, storageKey string) error {
	return nil
}
func (m *mockWorkerStorage) GetObjectSize(ctx context.Context, storageKey string) (int64, error) {
	return int64(len(m.content)), nil
}
func (m *mockWorkerStorage) GeneratePresignedUploadURL(ctx context.Context, storageKey string, contentType string, expiry time.Duration) (string, error) {
	return "", nil
}
func (m *mockWorkerStorage) GeneratePresignedDownloadURL(ctx context.Context, storageKey string, expiry time.Duration, filename string, inline bool) (string, error) {
	return "", nil
}
func (m *mockWorkerStorage) List(ctx context.Context, prefix string) ([]string, error) {
	return nil, nil
}
func (m *mockWorkerStorage) InitiateMultipartUpload(ctx context.Context, storageKey string, contentType string) (string, error) {
	return "", nil
}
func (m *mockWorkerStorage) GeneratePresignedUploadPartURL(ctx context.Context, storageKey string, uploadID string, partNumber int32, expiry time.Duration) (string, error) {
	return "", nil
}
func (m *mockWorkerStorage) CompleteMultipartUpload(ctx context.Context, storageKey string, uploadID string, parts []model.UploadPart) (string, error) {
	return "", nil
}
func (m *mockWorkerStorage) AbortMultipartUpload(ctx context.Context, storageKey string, uploadID string) error {
	return nil
}
func (m *mockWorkerStorage) AbortOrphanMultipartUploads(ctx context.Context, prefix string, olderThan time.Duration) error {
	return nil
}

func TestMediaWorker_ProcessVideo_MalformedAndNonVideoFallback(t *testing.T) {
	ctx := context.Background()

	// 1. Non-video extension (bypass attempt or incorrect handler call)
	mockStorageNonVideo := &mockWorkerStorage{content: []byte("sample text content")}
	wNonVideo := &MediaWorker{storage: mockStorageNonVideo}
	fileNonVideo := &model.File{
		ID:         "file-txt-1",
		Filename:   "document.txt",
		StorageKey: "files/document.txt",
	}

	poster, err := wNonVideo.processVideo(ctx, fileNonVideo)
	if err != nil {
		t.Fatalf("unexpected error on non-video file: %v", err)
	}
	if len(poster) == 0 {
		t.Fatal("expected non-empty fallback poster bytes")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(poster))
	if err != nil {
		t.Fatalf("expected valid JPEG poster from document: %v", err)
	}
	if cfg.Width == 0 || cfg.Height == 0 {
		t.Fatalf("expected valid image dimensions, got %dx%d", cfg.Width, cfg.Height)
	}

	// 2. Malformed / HLS pseudo-mp4 containing potential SSRF or local file references
	hlsExploitPayload := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,0\nhttp://169.254.169.254/latest/meta-data/\n")
	mockStorageHLS := &mockWorkerStorage{content: hlsExploitPayload}
	wHLS := &MediaWorker{storage: mockStorageHLS}
	fileHLS := &model.File{
		ID:         "file-hls-exploit",
		Filename:   "exploit.mp4",
		StorageKey: "files/exploit.mp4",
	}

	hlsPoster, err := wHLS.processVideo(ctx, fileHLS)
	if err != nil {
		t.Fatalf("unexpected error when processing malformed video: %v", err)
	}
	if len(hlsPoster) == 0 {
		t.Fatal("expected fallback poster for malformed video")
	}
	cfgHLS, err := jpeg.DecodeConfig(bytes.NewReader(hlsPoster))
	if err != nil {
		t.Fatalf("expected valid JPEG poster fallback for malformed video: %v", err)
	}
	if cfgHLS.Width == 0 || cfgHLS.Height == 0 {
		t.Fatalf("expected valid fallback poster dimensions, got %dx%d", cfgHLS.Width, cfgHLS.Height)
	}

	// 3. Random garbage binary data with .mp4 extension
	garbageBytes := []byte{0x00, 0xFF, 0xFE, 0x41, 0x42, 0x43, 0x12, 0x34, 0x56}
	mockStorageGarbage := &mockWorkerStorage{content: garbageBytes}
	wGarbage := &MediaWorker{storage: mockStorageGarbage}
	fileGarbage := &model.File{
		ID:         "file-garbage",
		Filename:   "corrupt.mp4",
		StorageKey: "files/corrupt.mp4",
	}

	garbagePoster, err := wGarbage.processVideo(ctx, fileGarbage)
	if err != nil {
		t.Fatalf("unexpected error processing garbage video: %v", err)
	}
	if len(garbagePoster) == 0 {
		t.Fatal("expected fallback poster for garbage video")
	}
	cfgGarbage, err := jpeg.DecodeConfig(bytes.NewReader(garbagePoster))
	if err != nil {
		t.Fatalf("expected valid JPEG poster fallback for garbage video: %v", err)
	}
	if cfgGarbage.Width == 0 || cfgGarbage.Height == 0 {
		t.Fatalf("expected valid fallback poster dimensions, got %dx%d", cfgGarbage.Width, cfgGarbage.Height)
	}
}
