package openai

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

// A namespaced handle cannot accidentally fall back to xAI after cache expiry,
// even if different credentials or providers return the same upstream ID.
const loomyVideoPrefix = "video-loomy-"

func isLoomyVideosModel(model string) bool {
	info := registry.GetGlobalRegistry().GetModelInfo(model, constant.Loomy)
	return info != nil && slices.Contains(info.SupportedOutputModalities, "video")
}

func loomyVideoForm(c *gin.Context, doc *ojson.Doc) error {
	if audio := c.PostForm("generate_audio"); audio != "" {
		if audio != "true" && audio != "false" {
			return fmt.Errorf("generate_audio must be true or false")
		}
		_ = doc.Set("generate_audio", audio == "true")
	}
	for _, key := range []string{"last_frame", "reference_images", "reference_images[]", "frame_images"} {
		if c.PostForm(key) != "" || (c.Request.MultipartForm != nil && len(c.Request.MultipartForm.File[key]) != 0) {
			return fmt.Errorf("Loomy video only accepts a first frame")
		}
	}
	refs := c.PostFormArray("input_reference")
	if len(refs) > 1 || (len(refs) != 0 && doc.Get("input_reference").Exists()) {
		return fmt.Errorf("only one input_reference is allowed")
	}
	if len(refs) == 1 {
		_ = doc.Set("input_reference", refs[0])
	}
	if form := c.Request.MultipartForm; form != nil && len(form.File["input_reference"]) > 0 {
		files := form.File["input_reference"]
		if len(files) != 1 || doc.Get("input_reference").Exists() {
			return fmt.Errorf("only one input_reference is allowed")
		}
		if files[0].Size > helps.LoomyVideoMaxBytes {
			return fmt.Errorf("Loomy video request exceeds 3 MiB: %w", &http.MaxBytesError{Limit: helps.LoomyVideoMaxBytes})
		}
		data, err := multipartFileToDataURL(files[0])
		if err != nil {
			return err
		}
		_ = doc.Set("input_reference", data)
	}
	return nil
}

func (h *OpenAIAPIHandler) createLoomyVideo(c *gin.Context, model string, raw []byte) {
	ctx, cancel := h.GetContextWithCancel(h, c, context.Background())
	var authID string
	ctx = handlers.WithSelectedAuthIDCallback(ctx, func(selected string) { authID = selected })
	resp, headers, failure := h.ExecuteWithAuthManager(ctx, xaiVideosHandlerType, model, raw, "")
	if failure != nil {
		h.WriteErrorResponse(c, failure)
		cancel(failure.Error)
		return
	}
	upstreamID := ojson.GetBytesNoCopy(resp, "id").String()
	if authID == "" || !helps.ValidLoomyVideoID(upstreamID) {
		err := fmt.Errorf("missing Loomy video task or account")
		h.WriteErrorResponse(c, &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: err})
		cancel(err)
		return
	}
	handle := loomyVideoPrefix + uuid.NewString()
	h.saveVideoBinding(ctx, handle, authID, model, strings.Clone(upstreamID))
	writeLoomyVideoTask(c, handle, resp, headers)
	cancel(nil)
}

func writeLoomyVideoTask(c *gin.Context, handle string, resp []byte, headers http.Header) {
	doc := ojson.NewDoc(resp)
	_ = doc.Set("id", handle)
	handlers.WriteUpstreamHeaders(c.Writer.Header(), headers)
	c.Writer.Header().Del("Content-Length")
	c.Data(http.StatusOK, "application/json", doc.Bytes())
}

func (h *OpenAIAPIHandler) readLoomyVideo(c *gin.Context, handle string, content bool) {
	ctx, cancel := h.GetContextWithCancel(h, c, context.Background())
	binding, err := lookupVideoBinding(ctx, handle)
	if err != nil {
		err = fmt.Errorf("video binding unavailable")
		h.WriteErrorResponse(c, &interfaces.ErrorMessage{StatusCode: http.StatusServiceUnavailable, Error: err})
		cancel(err)
		return
	}
	if binding.authID == "" || !helps.ValidLoomyVideoID(binding.upstreamID) || !isLoomyVideosModel(binding.model) {
		err = fmt.Errorf("unknown or expired Loomy video task")
		h.WriteErrorResponse(c, &interfaces.ErrorMessage{StatusCode: http.StatusNotFound, Error: err})
		cancel(err)
		return
	}
	ctx = handlers.WithPinnedAuthID(ctx, binding.authID)
	doc := ojson.NewDocString(`{}`)
	_ = doc.Set("request_id", binding.upstreamID)
	if !content {
		resp, headers, failure := h.ExecuteWithAuthManager(ctx, xaiVideosHandlerType, binding.model, doc.Bytes(), "videos/retrieve")
		if failure != nil {
			h.WriteErrorResponse(c, failure)
			cancel(failure.Error)
			return
		}
		h.saveVideoBinding(ctx, handle, binding.authID, binding.model, binding.upstreamID)
		writeLoomyVideoTask(c, handle, resp, headers)
		cancel(nil)
		return
	}
	chunks, headers, failures := h.ExecuteStreamWithAuthManager(ctx, xaiVideosHandlerType, binding.model, doc.Bytes(), "videos/content")
	for chunks != nil || failures != nil {
		select {
		case <-ctx.Done():
			cancel(ctx.Err())
			return
		case failure, ok := <-failures:
			if !ok {
				failures = nil
				continue
			}
			if !c.Writer.Written() {
				h.WriteErrorResponse(c, failure)
			}
			cancel(failure.Error)
			return
		case chunk, ok := <-chunks:
			if !ok {
				chunks = nil
				continue
			}
			if !c.Writer.Written() {
				contentType := headers.Get("Content-Type")
				if !strings.HasPrefix(contentType, "video/") {
					contentType = "video/mp4"
				}
				c.Header("Content-Type", contentType)
				if length := headers.Get("Content-Length"); length != "" {
					c.Header("Content-Length", length)
				}
			}
			if _, err := c.Writer.Write(chunk); err != nil {
				cancel(err)
				return
			}
		}
	}
	cancel(nil)
}
