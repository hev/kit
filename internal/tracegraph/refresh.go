package tracegraph

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Attempt preserves transcript identity independently of a dispatch trace ID.
type Attempt struct {
	Number         int    `json:"number"`
	SessionID      string `json:"session_id"`
	TraceID        string `json:"trace_id,omitempty"`
	SourceRevision string `json:"source_revision,omitempty"`
}

type refreshSource struct {
	Namespace   string `json:"namespace"`
	ID          string `json:"id"`
	HistoryFile string `json:"history_file,omitempty"`
	ResultFile  string `json:"result_file,omitempty"`
}

// Only these fields can leave a local Kit result file.
type sourceResult struct {
	SessionID string `json:"session_id"`
	TraceID   string `json:"trace_id"`
	Head      string `json:"head_sha"`
}

// Optional provenance can be filled, but never erased or replaced for an attempt.
func mergeAttemptResult(previous, current sourceResult) (sourceResult, error) {
	if previous.SessionID != "" && previous.SessionID != current.SessionID {
		return sourceResult{}, errors.New("refresh would replace an existing attempt's session")
	}
	if current.TraceID == "" {
		current.TraceID = previous.TraceID
	} else if previous.TraceID != "" && current.TraceID != previous.TraceID {
		return sourceResult{}, errors.New("refresh would replace an existing attempt's trace identity")
	}
	if current.Head == "" {
		current.Head = previous.Head
	} else if previous.Head != "" && current.Head != previous.Head {
		return sourceResult{}, errors.New("refresh would replace an existing attempt's source revision")
	}
	return current, nil
}

func readLocalJSON(path string, out any, strict bool) error {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxManifestBytes {
		return errors.New("refresh source must be a regular file of at most 128 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return errors.New("cannot open refresh source")
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxManifestBytes {
		return errors.New("refresh source must be a regular file of at most 128 KiB")
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxManifestBytes+1))
	if err != nil || len(b) > MaxManifestBytes {
		return errors.New("cannot read bounded refresh source")
	}
	if err := uniqueManifestKeys(json.NewDecoder(bytes.NewReader(b)), 0); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if strict {
		d.DisallowUnknownFields()
	}
	if d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid refresh source JSON")
	}
	return nil
}

// Refresh projects explicitly selected local metadata into a new manifest.
// It does not discover sources, write files, contact Layer or sync records.
func Refresh(m Manifest, sourceFile string, members []string, max int) (Manifest, error) {
	if err := m.Validate(members, max); err != nil {
		return Manifest{}, err
	}
	var mapping struct {
		Version int             `json:"version"`
		Sources []refreshSource `json:"sources"`
	}
	if err := readLocalJSON(sourceFile, &mapping, true); err != nil {
		return Manifest{}, err
	}
	if mapping.Version != 1 || len(mapping.Sources) == 0 || len(mapping.Sources) > max {
		return Manifest{}, errors.New("refresh requires version 1 and 1..max-records explicit sources")
	}
	m.Records = append([]Record(nil), m.Records...)
	indices := map[ID]int{}
	for i, r := range m.Records {
		indices[r.Identity()] = i
	}
	seen := map[ID]bool{}
	read := func(path string, out any) error {
		if !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(sourceFile), path)
		}
		return readLocalJSON(path, out, false)
	}
	for _, src := range mapping.Sources {
		id := ID{src.Namespace, src.ID}
		i, ok := indices[id]
		if !ok || seen[id] {
			return Manifest{}, errors.New("refresh source must select a distinct existing scoped record")
		}
		seen[id] = true
		r := &m.Records[i]
		var latest sourceResult
		if src.ResultFile != "" {
			if err := read(src.ResultFile, &latest); err != nil {
				return Manifest{}, err
			}
		}
		switch r.Kind {
		case "order":
			if src.HistoryFile == "" {
				return Manifest{}, errors.New("order refresh requires history_file")
			}
			var h struct {
				Attempts []struct {
					Number int           `json:"number"`
					Result *sourceResult `json:"result"`
				} `json:"attempts"`
			}
			if err := read(src.HistoryFile, &h); err != nil {
				return Manifest{}, err
			}
			if len(h.Attempts) < 1 || len(h.Attempts) > 100 {
				return Manifest{}, errors.New("order refresh requires 1..100 completed attempt identities")
			}
			if src.ResultFile != "" {
				previous := h.Attempts[len(h.Attempts)-1].Result
				if previous != nil {
					var err error
					latest, err = mergeAttemptResult(*previous, latest)
					if err != nil {
						return Manifest{}, err
					}
				}
				h.Attempts[len(h.Attempts)-1].Result = &latest
			}
			previous := r.Attempts
			r.Attempts = make([]Attempt, 0, len(h.Attempts))
			for _, a := range h.Attempts {
				if a.Result == nil {
					return Manifest{}, errors.New("order attempt is missing result session_id")
				}
				r.Attempts = append(r.Attempts, Attempt{Number: a.Number, SessionID: a.Result.SessionID, TraceID: a.Result.TraceID, SourceRevision: a.Result.Head})
			}
			if r.Attempts[0].SessionID != r.SessionID {
				return Manifest{}, errors.New("refresh would replace the order's original first session")
			}
			if len(previous) > len(r.Attempts) {
				return Manifest{}, errors.New("refresh would remove existing attempt citations")
			}
			for j, old := range previous {
				current := &r.Attempts[j]
				merged, err := mergeAttemptResult(
					sourceResult{SessionID: old.SessionID, TraceID: old.TraceID, Head: old.SourceRevision},
					sourceResult{SessionID: current.SessionID, TraceID: current.TraceID, Head: current.SourceRevision})
				if err != nil {
					return Manifest{}, err
				}
				current.TraceID, current.SourceRevision = merged.TraceID, merged.Head
			}
		case "run", "evidence":
			if src.HistoryFile != "" || src.ResultFile == "" || r.SourceRevision == "" || latest.Head != r.SourceRevision {
				return Manifest{}, errors.New("run/evidence refresh requires result_file matching source_revision")
			}
			if r.Kind == "run" && latest.SessionID != r.SessionID {
				return Manifest{}, errors.New("refresh would replace the run's original session")
			}
			if latest.SessionID == r.SessionID {
				if latest.TraceID == "" {
					latest.TraceID = r.TraceID
				} else if r.TraceID != "" && latest.TraceID != r.TraceID {
					return Manifest{}, errors.New("refresh would replace the session's original trace identity")
				}
			}
			r.SessionID, r.TraceID = latest.SessionID, latest.TraceID
		default:
			return Manifest{}, errors.New("refresh sources support only order, run and evidence records; other identities stay unchanged")
		}
	}
	if err := m.Validate(members, max); err != nil {
		return Manifest{}, err
	}
	return m, nil
}
