package sandbox

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var ErrRemoteNotFound = errors.New("sandbox: remote snapshot not found")

// RemoteStore streams objects. Implementations must honor cancellation for the
// entire stream lifetime. Only ErrRemoteNotFound permits a base fallback.
type RemoteStore interface {
	Get(context.Context, string) (io.ReadCloser, error)
	Put(context.Context, string, io.Reader, int64) error
}

type s3Remote struct {
	client *minio.Client
	bucket string
}

func NewS3Remote(c RemoteConfig) (RemoteStore, error) {
	c, e := c.normalized()
	if e != nil {
		return nil, e
	}
	if c.Bucket == "" {
		return nil, errors.New("sandbox: S3 remote disabled")
	}
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 8, MaxConnsPerHost: 8}
	creds := credentials.NewChainCredentials([]credentials.Provider{&credentials.EnvAWS{}, &credentials.FileAWSCredentials{}, &credentials.IAM{Client: &http.Client{Timeout: 10 * time.Second}}})
	endpoint := "s3.amazonaws.com"
	if c.Region != "" {
		endpoint = "s3." + c.Region + ".amazonaws.com"
	}
	client, e := minio.New(endpoint, &minio.Options{Creds: creds, Secure: true, Region: c.Region, Transport: tr})
	if e != nil {
		return nil, errors.New("sandbox: cannot initialize S3 client")
	}
	// Prevent SDK diagnostics from exposing credentials, URLs or local paths.
	return &s3Remote{client, c.Bucket}, nil
}
func remoteError(e error) error {
	if e == nil {
		return nil
	}
	r := minio.ToErrorResponse(e)
	if r.Code == "NoSuchKey" || r.Code == "NotFound" {
		return ErrRemoteNotFound
	}
	return errors.New("sandbox: S3 operation failed")
}
func (s *s3Remote) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	ctx, cancel := context.WithTimeout(ctx, objectTimeout)
	o, e := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if e != nil {
		cancel()
		return nil, remoteError(e)
	}
	if _, e = o.Stat(); e != nil {
		o.Close()
		cancel()
		return nil, remoteError(e)
	}
	return &remoteBody{ReadCloser: o, cancel: cancel}, nil
}
func (s *s3Remote) Put(ctx context.Context, key string, r io.Reader, n int64) error {
	ctx, cancel := context.WithTimeout(ctx, objectTimeout)
	defer cancel()
	_, e := s.client.PutObject(ctx, s.bucket, key, r, n, minio.PutObjectOptions{ContentType: "application/octet-stream", PartSize: 16 << 20, NumThreads: 1})
	return remoteError(e)
}

// The deadline remains live until the streamed body is consumed and closed.
type remoteBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *remoteBody) Read(p []byte) (int, error) {
	n, e := b.ReadCloser.Read(p)
	if e != nil && e != io.EOF {
		e = remoteError(e)
	}
	return n, e
}
func (b *remoteBody) Close() error { defer b.cancel(); return remoteError(b.ReadCloser.Close()) }
