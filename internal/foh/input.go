package foh

import (
	"errors"
	"regexp"
	"strings"
)

var (
	errImageInput = errors.New("Ergo accepts text only. Remove the image and send a text description instead.")
	imageEmbed    = regexp.MustCompile("(?i)!\\[[^\\r\\n]*\\]\\(|<img[\\s>]|data:image/[a-z0-9.+-]+[;,]")
)

func validateTextInput(text string) error {
	if imageEmbed.MatchString(text) || strings.Contains(text, "\x1b_G") ||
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
