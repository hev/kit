package foh

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// imageCapableAliases is the curated list of gateway aliases that accept
// OpenAI-style image_url content parts. The gateway (kit-cloud team worker)
// owns the alias catalog and exposes no modality metadata, so this list is
// kept by hand: hev-core and hev-core-summarize are refused by the gateway
// with unsupported_image_modality, and every alias not listed here is treated
// as text-only so a new or unknown alias fails closed.
var imageCapableAliases = map[string]bool{
	"gpt-6-sol":   true,
	"gpt-6-astra": true,
}

// maxImageRequestBytes keeps image-bearing requests under the gateway's 4 MiB
// request body limit, with room for the JSON envelope and tool specs.
const maxImageRequestBytes = 4<<20 - 64<<10

var (
	errTextImage = errors.New("image data in message text is not sent: attach images with Ctrl+V or by pasting an image file path")
	imageDataURL = regexp.MustCompile(`(?i)data:image/[a-z0-9.+-]+[;,]`)
)

// ImageInputError reports an image sent to a model that accepts text only.
type ImageInputError struct{ Model string }

func (e *ImageInputError) Error() string {
	return fmt.Sprintf("model %s accepts text only and cannot read images. Press Esc to remove the image, or switch to an image-capable model (%s) with /model.",
		e.Model, strings.Join(ImageCapableAliases(), ", "))
}

// ImageCapableAliases lists the curated image-capable gateway aliases.
func ImageCapableAliases() []string {
	out := make([]string, 0, len(imageCapableAliases))
	for alias := range imageCapableAliases {
		out = append(out, alias)
	}
	sort.Strings(out)
	return out
}

// modelAlias strips a scope/<name>/ selector down to the gateway alias.
func modelAlias(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return DefaultModel
	}
	if selector, ok := strings.CutPrefix(model, scopedModelPrefix); ok {
		if _, alias, found := strings.Cut(selector, "/"); found {
			return alias
		}
		return DefaultModel
	}
	return model
}

// SupportsImages reports whether the model's gateway alias accepts images.
// Unknown aliases are text-only.
func SupportsImages(model string) bool {
	return imageCapableAliases[modelAlias(model)]
}

func validateTextInput(text string) error {
	if imageDataURL.MatchString(text) || hasBinaryImage(text) || strings.Contains(text, "\x1b_G") ||
		strings.Contains(text, "\x1b]1337;File=") || strings.Contains(text, "\x1bPq") {
		return errTextImage
	}
	return nil
}

func hasImages(messages []Message) bool {
	for _, message := range messages {
		if len(message.Images) > 0 {
			return true
		}
	}
	return false
}

// validateChatInput is the gate every gateway request passes before any
// network call: user text may never smuggle image bytes, and attached images
// are allowed only for image-capable aliases and only on user messages.
func validateChatInput(model string, messages []Message) error {
	for _, message := range messages {
		if message.Role == "user" {
			if err := validateTextInput(message.Content); err != nil {
				return err
			}
		}
		if len(message.Images) == 0 {
			continue
		}
		if message.Role != "user" {
			return errors.New("images may only be attached to user messages")
		}
		if !SupportsImages(model) {
			return &ImageInputError{Model: modelAlias(model)}
		}
		if len(message.Images) > maxPendingImages {
			return fmt.Errorf("at most %d images may be attached to one message", maxPendingImages)
		}
		for _, img := range message.Images {
			if err := img.validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

// Terminal paste may already have replaced invalid UTF-8 bytes with U+FFFD.
func hasBinaryImage(text string) bool {
	for _, signature := range []string{"\x89PNG\r\n\x1a\n", "\uFFFDPNG\r\n\x1a\n", "\xff\xd8\xff", "GIF87a", "GIF89a"} {
		if strings.HasPrefix(text, signature) {
			return true
		}
	}
	return len(text) >= 12 && strings.HasPrefix(text, "RIFF") && text[8:12] == "WEBP"
}
