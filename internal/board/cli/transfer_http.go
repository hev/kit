package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hev/kit/internal/board/store"
	"github.com/hev/kit/pkg/kitapi"
)

const (
	transferTimeout     = 15 * time.Second
	transferAttempts    = 4
	maxTransferResponse = 64 << 20
	maxTransferThreads  = 100000
)

type transferHTTP struct {
	base string
	http *http.Client
	kit  *kitapi.Client
}

func newTransferHTTP(base string, active bool) (transferHTTP, error) {
	if active && KitClient != nil {
		k := *KitClient
		k.Retries = 0 // Retry writes only after checking their migration markers.
		if !kitapi.ValidBaseURL(k.API) {
			return transferHTTP{}, errors.New("invalid hosted board URL")
		}
		return transferHTTP{kit: &k, base: k.API}, nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return transferHTTP{}, errors.New("board URL must be HTTP(S) without credentials, query or fragment")
	}
	h := &http.Client{
		Timeout:       transferTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if active {
		h.Transport = inProcess{}
	}
	return transferHTTP{base: strings.TrimRight(u.String(), "/"), http: h}, nil
}

// Keep status and retry timing, never URLs, filesystem paths, or response bodies.
type transferHTTPError struct {
	status int
	wait   time.Duration
}

func (e *transferHTTPError) Error() string {
	if e.status == 0 {
		return "board request failed in transit"
	}
	return fmt.Sprintf("board returned HTTP %d", e.status)
}

func transferStatus(err error, status int) bool {
	var e *transferHTTPError
	return errors.As(err, &e) && e.status == status
}

func (a transferHTTP) request(method, path, contentType string, data []byte, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), transferTimeout)
	defer cancel()
	if a.kit != nil {
		p, err := url.Parse(path)
		if err != nil {
			return nil, errors.New("invalid board request")
		}
		route := "/v1/board" + strings.TrimPrefix(p.Path, "/api")
		if strings.HasPrefix(p.Path, "/blob/") {
			route = "/v1/board/blobs/" + strings.TrimPrefix(p.Path, "/blob/")
		}
		raw, err := a.kit.DoRaw(ctx, method, route, p.Query(), data)
		if err != nil {
			var e *kitapi.Error
			switch {
			case errors.As(err, &e):
				return nil, &transferHTTPError{status: e.Status, wait: e.RetryAfter}
			case errors.Is(err, kitapi.ErrUnauthorized):
				return nil, &transferHTTPError{status: http.StatusUnauthorized}
			default:
				return nil, &transferHTTPError{}
			}
		}
		if int64(len(raw)) > limit {
			return nil, errors.New("board response exceeds the transfer limit")
		}
		return raw, nil
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("invalid board request")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &transferHTTPError{}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &transferHTTPError{status: resp.StatusCode, wait: transferRetryAfter(resp.Header.Get("Retry-After"))}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, &transferHTTPError{}
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("board response exceeds the transfer limit")
	}
	return raw, nil
}

func transferRetryAfter(value string) time.Duration {
	if n, err := strconv.Atoi(value); err == nil && n >= 0 {
		return time.Duration(min(n, 2)) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return time.Until(date)
	}
	return 0
}

// check reconciles any uncertain write, even on the final attempt. If the
// read fails we stop rather than replaying a potentially committed request.
func transferRetry(send func() error, check func() (bool, error)) error {
	for attempt := 0; ; attempt++ {
		err := send()
		var e *transferHTTPError
		if !errors.As(err, &e) || (e.status != 0 && e.status != 429 && e.status < 500) {
			return err
		}
		if check != nil || attempt+1 < transferAttempts {
			delay := max(100*time.Millisecond<<attempt, min(e.wait, 2*time.Second))
			time.Sleep(delay)
		}
		if check != nil {
			found, lookupErr := check()
			if lookupErr != nil {
				return fmt.Errorf("could not verify an uncertain write: %w", lookupErr)
			}
			if found {
				return nil
			}
		}
		if attempt+1 == transferAttempts {
			return err
		}
	}
}

func (a transferHTTP) get(path string, limit int64) ([]byte, error) {
	var data []byte
	err := transferRetry(func() error {
		var err error
		data, err = a.request(http.MethodGet, path, "", nil, limit)
		return err
	}, nil)
	return data, err
}

func (a transferHTTP) getJSON(path string, out any) error {
	data, err := a.get(path, maxTransferResponse)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, out) != nil {
		return errors.New("board returned malformed JSON")
	}
	return nil
}

func (a transferHTTP) post(path string, in, out any, check func() (bool, error)) error {
	payload, err := json.Marshal(in)
	if err != nil {
		return errors.New("could not encode board write")
	}
	return transferRetry(func() error {
		data, err := a.request(http.MethodPost, path, "application/json", payload, maxTransferResponse)
		if err != nil {
			return err
		}
		if out != nil && json.Unmarshal(data, out) != nil {
			// A successful status still leaves a write to reconcile if its
			// response is unusable.
			return &transferHTTPError{}
		}
		return nil
	}, check)
}

func (a transferHTTP) threads(tag string) ([]store.Thread, error) {
	const page = 100
	var result []store.Thread
	seen := make(map[int64]bool)
	for offset := 0; offset <= maxTransferThreads; {
		var rows []store.Thread
		path := fmt.Sprintf("/api/threads?limit=%d&offset=%d&tag=%s", page, offset, url.QueryEscape(tag))
		if err := a.getJSON(path, &rows); err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return result, nil
		}
		for _, row := range rows {
			if row.ID <= 0 || seen[row.ID] {
				return nil, errors.New("board pagination repeated or returned an invalid thread; retry with a stable source")
			}
			seen[row.ID] = true
			result = append(result, row)
		}
		offset += len(rows)
	}
	return nil, errors.New("board exceeds the migration thread limit")
}

func transferThreadPath(id int64) string { return fmt.Sprintf("/api/threads/%d", id) }

func (a transferHTTP) thread(id int64) (store.ThreadSnapshot, error) {
	var t store.ThreadSnapshot
	err := a.getJSON(transferThreadPath(id)+"?peek=1", &t)
	if err == nil && (t.Thread.ID != id || len(t.Posts) == 0) {
		err = errors.New("board returned an incomplete thread")
	}
	return t, err
}
