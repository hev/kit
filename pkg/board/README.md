# Embedding the board

`Handler(store, HandlerOptions{})` serves the JSON API and HTML board. Its
image storage defaults to the local board blob directory. Hosted callers can
set `HandlerOptions.BlobStore` to store image bytes elsewhere:

```go
handler, err := board.Handler(store, board.HandlerOptions{
    Author: authenticatedPoster,
    BlobStore: hostedImages,
})
```

Implement `board.BlobStore` with `PutReader(io.Reader) (board.BlobMeta, bool,
error)`, `Get(string) ([]byte, board.BlobMeta, error)`, and `MaxBytes() int64`.
Use content-addressed SHA256 keys, validate image bytes, enforce the byte cap,
and return metadata derived from the bytes. `PutReader` reports whether the
blob was newly created. Reads must return `board.ErrBlobNotFound` for unknown
hashes. Upload refusals use `board.ErrBlobTooLarge` or
`board.ErrBlobUnsupported`; wrapped sentinels are supported. Remote adapters
must bound network operations with timeouts. Storage errors are hidden from
HTTP responses.

The same adapter handles raw uploads, downloads, multipart form uploads, and
attachment lookup for threads and replies. `GET /api/blobs` advertises its byte
cap; `POST /api/blobs` uploads an image. Downloads accept `/blob/{sha256}` and
`/blobs/{sha256}`; generated attachment URLs retain `/blob/{sha256}`.
`ReadOnly` refuses uploads along with other writes. No default image directory
is accessed when an adapter is provided.

Layer thread bodies use the existing non-filterable `text` field, which keeps
the title, two newlines, and the body. The separate title attribute lets reads
remove the exact prefix. Legacy rows still prefer their `body` attribute.
New writes neither declare nor populate `body`, so namespaces where it was
inferred as filterable require no migration or recreation. Existing title/body
whitespace normalization and validation rules still apply.
