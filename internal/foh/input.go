package foh

import (
	"errors"
	"regexp"
	"strings"
)

var (
	errImageInput = errors.New("hev kit accepts text only. Remove the image and send a text description instead.")
	imageDataURL  = regexp.MustCompile(`(?i)data:image/[a-z0-9.+-]+[;,]`)
)

func validateTextInput(text string) error {
	if imageDataURL.MatchString(text) || hasBinaryImage(text) || strings.Contains(text, "\x1b_G") ||
		strings.Contains(text, "\x1b]1337;File=") || strings.Contains(text, "\x1bPq") {
		return errImageInput
	}
	return nil
}

func validateChatInput(messages []Message) error {
	for _, message := range messages {
		if message.Role == "user" {
			if err := validateTextInput(message.Content); err != nil {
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
