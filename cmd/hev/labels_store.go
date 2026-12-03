package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hev/kit/internal/foh"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/pkg/kitapi"
)

const (
	labelsEndpoint = "/v1/labels"
	maxLabelBytes  = 64 << 10
)

// Label input can contain pasted credentials that are shorter than issued keys.
var labelSecret = regexp.MustCompile("(?i)(?:hev_|hvl_|hk_|sk-(?:ant-|proj-|or-v1-)?|tpuf_)[a-z0-9_-]+|op://[^\\s\"'<>]+|[a-z0-9/+]{40}\\b")

type runLabel struct {
	ID         string `json:"target_id"`
	Kind       string `json:"target_kind"`
	Verdict    string `json:"verdict,omitempty"`
	Reason     string `json:"reason_tag,omitempty"`
	Note       string `json:"ideal_note,omitempty"`
	PinnedEval bool   `json:"pinned_eval,omitempty"`
	EvalRule   string `json:"eval_rule,omitempty"`
}

type retroCounts struct {
	Gold        int `json:"gold"`
	Bad         int `json:"bad"`
	Exclude     int `json:"exclude"`
	PinnedEvals int `json:"pinned_evals"`
}

type runLabelStore struct {
	client *kitapi.Client
	key    string
	dir    string
}

func openRunLabels(ctx context.Context) (runLabelStore, error) {
	cfg, err := foh.LoadConfig("")
	if err != nil {
		return runLabelStore{}, errors.New("could not load gateway configuration")
	}
	// Labels belong to the signed-in account. Inference model scopes do
	// not select the account that owns a label.
	gateway, err := cfg.AccountGateway(ctx)
	if errors.Is(err, foh.ErrNoAPIKey) {
		home, err := os.UserHomeDir()
		if err != nil {
			return runLabelStore{}, errors.New("could not locate the local labels directory")
		}
		return runLabelStore{dir: filepath.Join(home, ".hev", "labels")}, nil
	}
	if errors.Is(err, foh.ErrLegacyKitKey) || (err == nil && !strings.HasPrefix(gateway.APIKey, "hev_")) {
		return runLabelStore{}, errors.New("labels require a gateway account key; run hev login")
	}
	if err != nil {
		return runLabelStore{}, errors.New("could not configure the labels gateway; check configuration or run hev login")
	}
	client := kitapi.New(gateway.BaseURL, gateway.APIKey)
	client.HTTP.Timeout = 15 * time.Second
	// A timed-out POST may already have committed. Leave retry decisions
	// to the caller rather than replay an update over another writer.
	client.Retries = 0
	return runLabelStore{client: client, key: gateway.APIKey}, nil
}

func (s runLabelStore) save(ctx context.Context, label runLabel) (runLabel, error) {
	if err := validateLabelText(label); err != nil {
		return runLabel{}, err
	}
	var salt [32]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return runLabel{}, errors.New("could not initialize label redaction")
	}
	scrubber, err := redact.New(salt[:])
	if err != nil {
		return runLabel{}, errors.New("could not initialize label redaction")
	}
	scrub := func(value string) string {
		value, _ = scrubber.Text(foh.Scrub(value, s.key))
		return labelSecret.ReplaceAllString(value, "[redacted]")
	}
	// Changing a credential-bearing ID could redirect the update to a
	// different target. Refuse it before touching either store.
	if scrub(label.ID) != label.ID {
		return runLabel{}, errors.New("target ID contains a credential")
	}
	label.Reason, label.Note, label.EvalRule = scrub(label.Reason), scrub(label.Note), scrub(label.EvalRule)
	if err := validateLabelText(label); err != nil {
		return runLabel{}, err
	}
	if s.client == nil {
		return s.saveLocal(ctx, label, scrub)
	}
	var stored runLabel
	if err := s.client.Do(ctx, http.MethodPost, labelsEndpoint, nil, label, &stored); err != nil {
		return runLabel{}, labelGatewayError(err)
	}
	if stored.ID != label.ID || stored.Kind != label.Kind || !validLabelVerdict(stored.Verdict) {
		return runLabel{}, errors.New("labels gateway returned an invalid label")
	}
	stored.Reason, stored.Note, stored.EvalRule = scrub(stored.Reason), scrub(stored.Note), scrub(stored.EvalRule)
	return stored, nil
}

func labelGatewayError(err error) error {
	// Remote error bodies, redirect locations and transport messages can
	// contain arbitrary credentials or filesystem paths.
	if errors.Is(err, kitapi.ErrUnauthorized) {
		return errors.New("labels gateway rejected the account key; run hev login")
	}
	var remote *kitapi.Error
	if errors.As(err, &remote) {
		return fmt.Errorf("labels gateway returned HTTP %d", remote.Status)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return errors.New("could not complete the labels gateway request")
}

func validateLabelText(label runLabel) error {
	for _, field := range []struct {
		name, value string
		limit       int
	}{
		{"target ID", label.ID, 512},
		{"--bad reason", label.Reason, 64},
		{"--note", label.Note, 4000},
		{"--rule", label.EvalRule, 4000},
	} {
		if len(field.value) > 4*field.limit || !utf8.ValidString(field.value) ||
			strings.ContainsRune(field.value, 0) || utf8.RuneCountInString(field.value) > field.limit {
			return fmt.Errorf("%s must be valid text of at most %d characters", field.name, field.limit)
		}
	}
	return nil
}

func validLabelVerdict(verdict string) bool {
	return verdict == "gold" || verdict == "bad" || verdict == "exclude"
}

func (s runLabelStore) saveLocal(ctx context.Context, update runLabel, scrub func(string) string) (runLabel, error) {
	if err := platformops.MkdirAll(s.dir, 0700); err != nil {
		return runLabel{}, errors.New("could not create the local labels directory")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	unlock, err := lockRunLabels(ctx, filepath.Join(s.dir, ".lock"))
	if err != nil {
		return runLabel{}, err
	}
	defer unlock()

	// Target IDs are opaque, including IDs with path separators. Hash the
	// kind and ID together so no input can select a path outside this store.
	name := fmt.Sprintf("%x.json", sha256.Sum256([]byte(update.Kind+"\x00"+update.ID)))
	path := filepath.Join(s.dir, name)
	stored, err := readRunLabel(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		stored = runLabel{Kind: update.Kind, ID: update.ID, Verdict: "gold"}
	case err != nil || stored.ID != update.ID || stored.Kind != update.Kind:
		return runLabel{}, errors.New("could not read the existing local label")
	}
	if update.Verdict != "" {
		stored.Verdict = update.Verdict
	}
	if update.Reason != "" {
		stored.Reason = update.Reason
	}
	if update.Note != "" {
		stored.Note = update.Note
	}
	if update.PinnedEval {
		stored.PinnedEval, stored.EvalRule = true, update.EvalRule
	}
	if stored.Verdict == "exclude" {
		stored.PinnedEval = false
	}
	stored.Reason, stored.Note, stored.EvalRule = scrub(stored.Reason), scrub(stored.Note), scrub(stored.EvalRule)
	data, err := json.Marshal(stored)
	if err != nil || len(data) > maxLabelBytes {
		return runLabel{}, errors.New("could not encode the local label")
	}
	if err := platformops.WriteFileAtomic(path, data, 0600); err != nil {
		return runLabel{}, errors.New("could not save the local label")
	}
	return stored, nil
}

func lockRunLabels(ctx context.Context, path string) (func(), error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		unlock, err := platformops.LockPath(path, true)
		if err == nil {
			return unlock, nil
		}
		if !platformops.IsLockBusy(err) {
			return nil, errors.New("could not lock the local labels store")
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the local labels store: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func readRunLabel(path string) (runLabel, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return runLabel{}, err
	}
	if !info.Mode().IsRegular() {
		return runLabel{}, errors.New("invalid local label file")
	}
	f, err := os.Open(path)
	if err != nil {
		return runLabel{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxLabelBytes+1))
	var label runLabel
	if err != nil || len(data) > maxLabelBytes || json.Unmarshal(data, &label) != nil || !validLabelVerdict(label.Verdict) {
		return runLabel{}, errors.New("invalid local label")
	}
	return label, nil
}

func (s runLabelStore) status(ctx context.Context) (retroCounts, error) {
	if s.client != nil {
		var queue struct {
			Summary *retroCounts `json:"summary"`
		}
		if err := s.client.Do(ctx, http.MethodGet, labelsEndpoint+"/queue", nil, nil, &queue); err != nil {
			return retroCounts{}, labelGatewayError(err)
		}
		if queue.Summary == nil {
			return retroCounts{}, errors.New("labels gateway returned no queue summary")
		}
		return *queue.Summary, nil
	}

	var counts retroCounts
	dir, err := os.Open(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return counts, nil
	}
	if err != nil {
		return counts, errors.New("could not open the local labels directory")
	}
	defer dir.Close()
	for {
		if err := ctx.Err(); err != nil {
			return retroCounts{}, err
		}
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			label, err := readRunLabel(filepath.Join(s.dir, entry.Name()))
			if err != nil {
				return retroCounts{}, errors.New("could not read a local label")
			}
			switch label.Verdict {
			case "gold":
				counts.Gold++
			case "bad":
				counts.Bad++
			case "exclude":
				counts.Exclude++
			}
			if label.PinnedEval {
				counts.PinnedEvals++
			}
		}
		if err == io.EOF {
			return counts, nil
		}
		if err != nil {
			return retroCounts{}, errors.New("could not list local labels")
		}
	}
}
