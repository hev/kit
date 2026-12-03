package foh

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
)

const (
	imageGenName    = "image_gen"
	imageGenTimeout = 65 * time.Second
	maxImageBytes   = 20_000_000
)

type imageGenRequest struct {
	Prompt      string `json:"prompt"`
	Model       string `json:"model"`
	AspectRatio string `json:"aspect_ratio"`
	Size        string `json:"size"`
}

type imageGenResponse struct {
	MIMEType  string `json:"mime_type"`
	Data      []byte `json:"data_base64"`
	Model     string `json:"model"`
	LatencyMS int64  `json:"latency_ms"`
}

var (
	imageSlugSeparator = regexp.MustCompile(`[^a-z0-9]+`)
	imageModelLabel    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$`)
)

func (c *Client) generateImage(ctx context.Context, input imageGenRequest) (imageGenResponse, error) {
	var result imageGenResponse
	if validateToolGatewayOrigin(c.BaseURL) != nil || !strings.HasPrefix(c.APIKey, "hev_") {
		return result, errors.New("image generation requires a trusted Club Kit gateway and key")
	}
	input.Prompt = Scrub(input.Prompt, c.APIKey)
	body, err := json.Marshal(input)
	if err != nil {
		return result, errors.New("could not encode image generation request")
	}
	ctx, cancel := context.WithTimeout(ctx, imageGenTimeout)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodPost, "/v1/images/generate", bytes.NewReader(body))
	if err != nil {
		return result, errors.New("could not prepare image generation request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return result, errors.New("image generation request timed out")
		}
		return result, errors.New("image generation request failed")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return result, fmt.Errorf("image generation authorization failed (HTTP %d)", resp.StatusCode)
	case http.StatusServiceUnavailable:
		return result, errors.New("image generation unavailable (HTTP 503)")
	default:
		return result, fmt.Errorf("image generation failed (HTTP %d)", resp.StatusCode)
	}

	// Bound both the JSON envelope and the decoded image.
	limit := int64(base64.StdEncoding.EncodedLen(maxImageBytes) + 4096)
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return result, errors.New("could not read image generation response")
	}
	if int64(len(data)) > limit {
		return result, errors.New("image generation response exceeds size limit")
	}
	if err := json.Unmarshal(data, &result); err != nil || len(result.Data) == 0 {
		return imageGenResponse{}, errors.New("invalid image generation response")
	}
	if len(result.Data) > maxImageBytes {
		return imageGenResponse{}, errors.New("generated image exceeds the 20 MB size limit")
	}
	result.Model = Scrub(result.Model, c.APIKey)
	return result, nil
}

func (t *Toolset) imageGenTool(generate func(context.Context, imageGenRequest) (imageGenResponse, error)) Tool {
	return Tool{
		Spec: FunctionSpec{
			Name:        imageGenName,
			Description: "Generate an image and save it as a new file in the workspace. When out_path is omitted, use a timestamp and prompt slug.",
			Parameters: schema(`{"type":"object","properties":{
				"prompt":{"type":"string"},
				"out_path":{"type":"string","description":"Workspace-relative file path in an existing directory. The extension follows the generated image format."},
				"aspect_ratio":{"type":"string","enum":["1:1","4:3","3:2","16:9","21:9","9:16","4:5","5:4","2:3","3:4"],"default":"1:1"},
				"model":{"type":"string","enum":["pro","flash"],"default":"pro"},
				"size":{"type":"string","enum":["1K","2K","4K"],"default":"1K"}
			},"required":["prompt"],"additionalProperties":false}`),
		},
		Timeout: scopeResolveTimeout + scopeVerifyTimeout + imageGenTimeout,
		Run: func(ctx context.Context, raw json.RawMessage) ToolResult {
			return t.runImageGen(ctx, raw, generate)
		},
	}
}

func (t *Toolset) runImageGen(ctx context.Context, raw json.RawMessage, generate func(context.Context, imageGenRequest) (imageGenResponse, error)) ToolResult {
	var args struct {
		imageGenRequest
		Path string `json:"out_path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return errResult("invalid image generation arguments")
	}
	req := args.imageGenRequest
	req.Prompt = strings.TrimSpace(Scrub(req.Prompt, t.secrets()...))
	if req.Prompt == "" {
		return errResult("image generation requires a non-empty prompt")
	}
	if req.AspectRatio == "" {
		req.AspectRatio = "1:1"
	}
	if req.Model == "" {
		req.Model = "pro"
	}
	if req.Size == "" {
		req.Size = "1K"
	}
	if !slices.Contains([]string{"pro", "flash"}, req.Model) ||
		!slices.Contains([]string{"1K", "2K", "4K"}, req.Size) ||
		!slices.Contains([]string{"1:1", "4:3", "3:2", "16:9", "21:9", "9:16", "4:5", "5:4", "2:3", "3:4"}, req.AspectRatio) {
		return errResult("invalid image generation model, size, or aspect ratio")
	}

	workspace, err := filepath.Abs(t.Cwd)
	if err != nil || t.Cwd == "" {
		return errResult("image generation requires an active workspace")
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return errResult("could not open the image output workspace")
	}
	defer root.Close()
	home, homeErr := os.UserHomeDir()
	homeInfo, statErr := os.Stat(home)
	rootInfo, rootErr := root.Stat(".")
	if homeErr != nil || statErr != nil || rootErr != nil {
		return errResult("could not verify the image output workspace")
	}
	if os.SameFile(rootInfo, homeInfo) {
		return errResult("image generation requires a workspace other than the home directory")
	}

	path := args.Path
	if path == "" {
		slug := strings.Trim(imageSlugSeparator.ReplaceAllString(strings.ToLower(req.Prompt), "-"), "-")
		slug = strings.TrimRight(slug[:min(len(slug), 48)], "-")
		if slug == "" {
			slug = "image"
		}
		path = time.Now().UTC().Format("20060102T150405.000000000Z") + "-" + slug
	}
	path = filepath.Clean(path)
	if filepath.IsAbs(path) {
		path, err = filepath.Rel(workspace, path)
	}
	if err != nil || path == "." || !filepath.IsLocal(path) || strings.Contains(path, ":") {
		return errResult("image output path must be inside the workspace")
	}
	// Root.Stat follows only symlinks that stay under this open workspace.
	parent, err := root.Stat(filepath.Dir(path))
	if err != nil || !parent.IsDir() {
		return errResult("image output parent must be an existing directory inside the workspace")
	}
	if info, err := root.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return errResult("image output path must name a regular file inside the workspace")
	}

	res, err := generate(ctx, req)
	if err != nil {
		return errResult("%s", err)
	}
	var ext string
	switch res.MIMEType {
	case "image/png":
		ext = ".png"
	case "image/jpeg":
		ext = ".jpg"
	case "image/webp":
		ext = ".webp"
	default:
		return errResult("image generation returned an unsupported MIME type")
	}
	if ctx.Err() != nil {
		return errResult("image generation canceled before saving")
	}
	if args.Path != "" {
		path = strings.TrimSuffix(path, filepath.Ext(path))
	}
	path += ext
	// Exclusive creation prevents replacing existing files, including hard links.
	f, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errResult("could not create image output file inside the workspace")
	}
	_, writeErr := f.Write(res.Data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = root.Remove(path)
		return errResult("could not save generated image")
	}

	model := Scrub(res.Model, t.secrets()...)
	if !imageModelLabel.MatchString(model) {
		model = req.Model
	}
	prompt := strings.Join(strings.Fields(ansi.Strip(req.Prompt)), " ")
	summary := truncateLine(prompt, 120)
	body := fmt.Sprintf("Model %s\nFile %q\nSize %d bytes", model, filepath.ToSlash(path), len(res.Data))
	return ToolResult{
		Content: fmt.Sprintf("%s\nFormat %s\nGateway latency %d ms", body, res.MIMEType, res.LatencyMS),
		Card:    &Card{Tool: imageGenName, Summary: summary, Body: body, OK: true},
	}
}
