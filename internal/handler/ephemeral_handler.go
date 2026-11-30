package handler

import (
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"
	"github.com/archaditya/bytevault/internal/model"
	"github.com/archaditya/bytevault/internal/repository"
	"github.com/archaditya/bytevault/internal/service"
)

type EphemeralHandler struct {
	service *service.EphemeralService
}

func NewEphemeralHandler(service *service.EphemeralService) *EphemeralHandler {
	return &EphemeralHandler{service: service}
}

// GET /api/v1/ephemeral/config (Public & Admin - reads ephemeral_settings table)
func (h *EphemeralHandler) GetConfig(c echo.Context) error {
	settings, err := h.service.GetSettings(c.Request().Context())
	if err != nil {
		return SendError(c, http.StatusInternalServerError, "Failed to load ephemeral settings")
	}
	return SendSuccess(c, http.StatusOK, settings, nil)
}

// POST /api/v1/admin/ephemeral-config (Admin Only - updates ephemeral_settings table)
func (h *EphemeralHandler) UpdateAdminConfig(c echo.Context) error {
	var req repository.EphemeralSettings
	if err := c.Bind(&req); err != nil {
		return SendError(c, http.StatusBadRequest, "invalid settings payload")
	}

	if err := h.service.UpdateSettings(c.Request().Context(), &req); err != nil {
		return SendError(c, http.StatusInternalServerError, "Failed to update settings in DB")
	}

	return SendSuccess(c, http.StatusOK, map[string]any{
		"message": "Ephemeral settings saved to database",
	}, nil)
}

// POST /api/v1/ephemeral/upload-session (Public Guest)
func (h *EphemeralHandler) CreateUploadSession(c echo.Context) error {
	var req struct {
		Filename    string  `json:"filename"`
		FileSize    int64   `json:"file_size"`
		ContentType string  `json:"content_type"`
		Password    *string `json:"password"`
	}

	if err := c.Bind(&req); err != nil || req.Filename == "" || req.FileSize <= 0 {
		return SendError(c, http.StatusBadRequest, "filename and file_size are required")
	}

	ip := c.RealIP()
	ua := c.Request().UserAgent()

	share, uploadURL, err := h.service.CreateUploadSession(
		c.Request().Context(),
		req.Filename,
		req.FileSize,
		req.ContentType,
		req.Password,
		&ip,
		&ua,
	)
	if err != nil {
		return SendError(c, http.StatusBadRequest, err.Error())
	}

	return SendSuccess(c, http.StatusCreated, map[string]any{
		"token":      share.Token,
		"upload_url": uploadURL,
		"expires_at": share.ExpiresAt,
	}, nil)
}

// POST /api/v1/ephemeral/multipart-session (Public Guest)
func (h *EphemeralHandler) CreateMultipartSession(c echo.Context) error {
	var req struct {
		Filename    string  `json:"filename"`
		FileSize    int64   `json:"file_size"`
		ContentType string  `json:"content_type"`
		Password    *string `json:"password"`
		PartCount   int     `json:"part_count"`
		IsLive      bool    `json:"is_live"`
	}

	if err := c.Bind(&req); err != nil {
		return SendError(c, http.StatusBadRequest, "Invalid request format")
	}
	if req.Filename == "" {
		return SendError(c, http.StatusBadRequest, "filename is required")
	}
	if req.FileSize <= 0 {
		return SendError(c, http.StatusBadRequest, "file_size must be greater than 0")
	}
	if req.PartCount <= 0 {
		return SendError(c, http.StatusBadRequest, "part_count must be at least 1")
	}

	ip := c.RealIP()
	ua := c.Request().UserAgent()

	share, uploadID, partURLs, err := h.service.CreateMultipartUploadSession(
		c.Request().Context(),
		req.Filename,
		req.FileSize,
		req.ContentType,
		req.Password,
		&ip,
		&ua,
		req.PartCount,
		req.IsLive,
	)
	if err != nil {
		return SendError(c, http.StatusBadRequest, err.Error())
	}

	return SendSuccess(c, http.StatusCreated, map[string]any{
		"token":      share.Token,
		"upload_id":  uploadID,
		"part_urls":  partURLs,
		"expires_at": share.ExpiresAt,
	}, nil)
}

// POST /api/v1/ephemeral/refresh-part-urls/:token (Public Guest)
func (h *EphemeralHandler) RefreshPartURLs(c echo.Context) error {
	token := c.Param("token")

	var req struct {
		UploadID    string  `json:"upload_id"`
		PartNumbers []int32 `json:"part_numbers"`
	}

	if err := c.Bind(&req); err != nil || req.UploadID == "" || len(req.PartNumbers) == 0 {
		return SendError(c, http.StatusBadRequest, "Invalid request: upload_id and part_numbers are required")
	}

	refreshedURLs, err := h.service.RefreshMultipartPartURLs(c.Request().Context(), token, req.UploadID, req.PartNumbers)
	if err != nil {
		return SendError(c, http.StatusBadRequest, err.Error())
	}

	return SendSuccess(c, http.StatusOK, map[string]any{
		"part_urls": refreshedURLs,
	}, nil)
}

// POST /api/v1/ephemeral/complete-multipart/:token (Public Guest)
func (h *EphemeralHandler) CompleteMultipartSession(c echo.Context) error {
	token := c.Param("token")

	var req struct {
		UploadID string             `json:"upload_id"`
		Parts    []model.UploadPart `json:"parts"`
	}

	if err := c.Bind(&req); err != nil || req.UploadID == "" || len(req.Parts) == 0 {
		return SendError(c, http.StatusBadRequest, "upload_id and parts are required")
	}

	err := h.service.CompleteMultipartUpload(c.Request().Context(), token, req.UploadID, req.Parts)
	if err != nil {
		return SendError(c, http.StatusInternalServerError, err.Error())
	}

	return SendSuccess(c, http.StatusOK, map[string]string{
		"message": "Multipart upload completed successfully",
	}, nil)
}

// POST /api/v1/ephemeral/abort-multipart/:token (Public Guest)
func (h *EphemeralHandler) AbortMultipartSession(c echo.Context) error {
	token := c.Param("token")

	var req struct {
		UploadID string `json:"upload_id"`
	}

	if err := c.Bind(&req); err != nil || req.UploadID == "" {
		return SendError(c, http.StatusBadRequest, "upload_id is required")
	}

	err := h.service.AbortMultipartUpload(c.Request().Context(), token, req.UploadID)
	if err != nil {
		return SendError(c, http.StatusInternalServerError, err.Error())
	}

	return SendSuccess(c, http.StatusOK, map[string]string{
		"message": "Multipart upload aborted",
	}, nil)
}

// POST /api/v1/ephemeral/progress/:token (Public Guest Sender)
func (h *EphemeralHandler) UpdateProgress(c echo.Context) error {
	token := c.Param("token")
	var req struct {
		ProgressPct   int   `json:"progress_pct"`
		UploadedBytes int64 `json:"uploaded_bytes"`
	}
	if err := c.Bind(&req); err != nil {
		return SendError(c, http.StatusBadRequest, "invalid progress payload")
	}

	if err := h.service.UpdateLiveProgress(c.Request().Context(), token, req.ProgressPct, req.UploadedBytes); err != nil {
		return SendError(c, http.StatusBadRequest, err.Error())
	}

	return SendSuccess(c, http.StatusOK, map[string]string{"status": "ok"}, nil)
}

// GET /api/v1/ephemeral/metadata/:token
func (h *EphemeralHandler) GetMetadata(c echo.Context) error {
	token := c.Param("token")
	share, err := h.service.GetMetadata(c.Request().Context(), token)
	if err != nil {
		return SendError(c, http.StatusNotFound, err.Error())
	}
	if share.Status == string(model.EphemeralStateActive) {
		c.Response().Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=120")
	}
	return SendSuccess(c, http.StatusOK, map[string]any{"share": share.ToMetadataDTO()}, nil)
}

// PATCH /api/v1/ephemeral/description/:token
func (h *EphemeralHandler) UpdateDescription(c echo.Context) error {
	token := c.Param("token")
	var req struct {
		Description string `json:"description"`
	}
	if err := c.Bind(&req); err != nil {
		return SendError(c, http.StatusBadRequest, "invalid request body")
	}
	if err := h.service.UpdateDescription(c.Request().Context(), token, req.Description); err != nil {
		return SendError(c, http.StatusBadRequest, err.Error())
	}
	return SendSuccess(c, http.StatusOK, map[string]any{"message": "Description updated"}, nil)
}

// POST /api/v1/ephemeral/download/:token
func (h *EphemeralHandler) Download(c echo.Context) error {
	token := c.Param("token")
	var req struct {
		Password *string `json:"password"`
	}
	_ = c.Bind(&req)

	downloadURL, err := h.service.RequestDownload(c.Request().Context(), token, req.Password)
	if err != nil {
		return SendError(c, http.StatusBadRequest, err.Error())
	}
	return SendSuccess(c, http.StatusOK, map[string]any{"download_url": downloadURL}, nil)
}

// GET /api/v1/admin/ephemeral-logs
func (h *EphemeralHandler) ListAdminLogs(c echo.Context) error {
	limit, _ := strconv.Atoi(c.QueryParam("limit"))
	offset, _ := strconv.Atoi(c.QueryParam("offset"))
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}

	shares, total, err := h.service.ListAllForAdmin(c.Request().Context(), limit, offset)
	if err != nil {
		return SendError(c, http.StatusInternalServerError, err.Error())
	}
	return SendSuccess(c, http.StatusOK, map[string]any{"shares": shares, "total": total}, nil)
}

// DELETE /api/v1/admin/ephemeral/:token
func (h *EphemeralHandler) AdminBurnShare(c echo.Context) error {
	token := c.Param("token")
	if token == "" {
		return SendError(c, http.StatusBadRequest, "token is required")
	}

	if err := h.service.AdminBurnShare(c.Request().Context(), token); err != nil {
		return SendError(c, http.StatusNotFound, err.Error())
	}

	return SendSuccess(c, http.StatusOK, map[string]string{"message": "Share successfully burned and removed"}, nil)
}

