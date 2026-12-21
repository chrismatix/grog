package caching

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"

	"github.com/chrismatix/grog/internal/caching/backends"
	"github.com/chrismatix/grog/internal/caching/cachectx"
)

// ErrCASFetchSkipped is returned by Cas.Load / Cas.LoadBytes when the caller
// has attached cachectx.WithSkipCASFetch to the context. It signals to output
// handlers that they must not materialize the output from the CAS, which
// triggers a re-run of the target (the intended behavior of the
// `no-cache-fetch` tag).
var ErrCASFetchSkipped = errors.New("cas fetch skipped: no-cache-fetch is set")

// Cas is a content-addressable store.
// That is: Every record is identified by its digest.
type Cas struct {
	backend backends.CacheBackend
	// Cache for exists queries since we assume that during the runtime of a build
	// the cache backend cannot lose a digest (grog does not delete during a build)
	keyExistsCache sync.Map
}

func NewCas(
	cache backends.CacheBackend,
) *Cas {
	return &Cas{
		backend: cache,
	}
}

func (c *Cas) GetBackend() backends.CacheBackend {
	return c.backend
}

// Write writes a digest for a given reader.
func (c *Cas) Write(ctx context.Context, digest string, reader io.Reader) error {
	if exists, err := c.Exists(ctx, digest); exists && err == nil {
		// If the digest already exists, we don't need to write it again
		return nil
	}

	err := c.backend.Set(ctx, "cas", digest, reader)
	if err == nil {
		// Mark the digest as existing in case later targets create the same digest
		c.keyExistsCache.Store(digest, true)
	}
	return err
}

// WriteBytes writes a digest for a given reader.
func (c *Cas) WriteBytes(ctx context.Context, digest string, content []byte) error {
	return c.Write(ctx, digest, bytes.NewReader(content))
}

// StagedWriter is re-exported so callers don't have to import the backends
// package just to type the streaming writer the ociproxy registry uses.
type StagedWriter = backends.StagedWriter

// BeginWrite opens a streaming writer that can be Commit'ed to the CAS once
// the caller has determined the digest of the bytes it pushed in. Used by
// the ociproxy registry to stream PATCH bodies straight into the backend
// without buffering them through a temp file first.
//
// The caller MUST call Commit (with the verified digest) or Cancel on the
// returned writer; deferring Cancel right after BeginWrite is the safe pattern.
func (c *Cas) BeginWrite(ctx context.Context) (StagedWriter, error) {
	return c.backend.BeginWrite(ctx)
}

// Load loads the content for a given digest.
func (c *Cas) Load(ctx context.Context, digest string) (io.ReadCloser, error) {
	if cachectx.IsSkipCASFetch(ctx) {
		return nil, ErrCASFetchSkipped
	}
	return c.backend.Get(ctx, "cas", digest)
}

// LoadBytes loads the content for a given digest directly into a byte slice.
func (c *Cas) LoadBytes(ctx context.Context, digest string) ([]byte, error) {
	if cachectx.IsSkipCASFetch(ctx) {
		return nil, ErrCASFetchSkipped
	}
	reader, err := c.backend.Get(ctx, "cas", digest)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

// Size returns the byte size of the CAS entry with the given digest. The
// ociproxy registry uses this to populate Content-Length headers on blob
// HEAD/GET responses, which the Docker daemon insists on.
func (c *Cas) Size(ctx context.Context, digest string) (int64, error) {
	return c.backend.Size(ctx, "cas", digest)
}

func (c *Cas) Exists(ctx context.Context, digest string) (bool, error) {
	if cached, ok := c.keyExistsCache.Load(digest); ok && cached.(bool) {
		return cached.(bool), nil
	}

	exists, err := c.backend.Exists(ctx, "cas", digest)
	if err != nil {
		return false, err
	}

	if exists {
		// Only cache if the key exists
		c.keyExistsCache.Store(digest, exists)
	}
	return exists, nil
}
