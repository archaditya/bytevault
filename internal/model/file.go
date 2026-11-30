package model

import (
	"time"
)

type File struct {
	ID              string     `json:"id"`
	UserID          string     `json:"user_id"`
	Filename        string     `json:"filename"`
	Description     *string    `json:"description,omitempty"`
	StorageProvider string     `json:"storage_provider"` // local, cloudinary, r2
	Bucket          *string    `json:"bucket,omitempty"` // Nullable for providers without buckets
	StorageKey      string     `json:"storage_key"`      // e.g., user/123/docs/resume.pdf
	ThumbnailKey    *string    `json:"thumbnail_key,omitempty"`
	ThumbnailURL    *string    `json:"thumbnail_url,omitempty"`
	FileSize        int64      `json:"file_size"`
	ContentType     string     `json:"content_type"`
	IsPublic        bool       `json:"is_public"`
	Status          string     `json:"status"`           // UPLOADING, READY, FAILED
	FolderID        *string    `json:"folder_id,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	DeletedAt       *time.Time `json:"-"`
	Downloads       int64      `json:"downloads"`

	// Internal field for full-text search (populated by background text extraction worker)
	ContentText     *string    `json:"-"`

	// User-provided and AI-generated labels for search and categorization
	Tags            []string   `json:"tags,omitempty"`

	// NSFW content moderation score (0.0 = safe, 1.0 = explicit)
	NSFWScore       float64    `json:"nsfw_score,omitempty"`

	// SHA-256 content hash for deduplication and integrity check
	ContentHash     *string    `json:"content_hash,omitempty"`

	// Upload performance metrics
	ChunkCount       int32      `json:"chunk_count"`
	UploadDurationMs int64      `json:"upload_duration_ms"`
	TransferSpeedBps int64      `json:"transfer_speed_bps"`

	// Enriched fields for user/admin views
	OwnerName       string     `json:"owner_name,omitempty"`
	OwnerEmail      string     `json:"owner_email,omitempty"`
}

type UploadPart struct {
	PartNumber int32 `json:"part_number"`
	ETag string `json:"etag"`
}
