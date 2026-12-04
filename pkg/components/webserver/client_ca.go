package webserver

import (
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// LoadCertPool reads a PEM bundle of CA certificates.
func LoadCertPool(file string) (*x509.CertPool, error) {
	content, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read the client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(content) {
		return nil, fmt.Errorf("no PEM certificate found in the client CA %s", file)
	}
	return pool, nil
}

// clientCAReloader reads the client CA bundle again on the first handshake
// after the file changes, so that a CA rotation applies without a restart.
type clientCAReloader struct {
	file    string
	mu      sync.Mutex
	modTime time.Time
	size    int64
	pool    *x509.CertPool
}

func newClientCAReloader(file string) (*clientCAReloader, error) {
	reloader := &clientCAReloader{file: file}
	if _, err := reloader.current(); err != nil {
		return nil, err
	}
	return reloader, nil
}

// current returns the CA pool, reloaded when the file changed. A file that
// cannot be loaded keeps the previous pool.
func (r *clientCAReloader) current() (*x509.CertPool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// os.Stat follows the symlinks that Kubernetes swaps on Secret updates.
	info, err := os.Stat(r.file)
	if err == nil && r.pool != nil && info.ModTime().Equal(r.modTime) && info.Size() == r.size {
		return r.pool, nil
	}
	var pool *x509.CertPool
	if err == nil {
		pool, err = LoadCertPool(r.file)
	}
	if err != nil {
		if r.pool == nil {
			return nil, err
		}
		slog.Error("Cannot reload the client CA, keeping the previous one", "error", err)
		return r.pool, nil
	}
	if r.pool != nil {
		slog.Info("Reloaded the client CA", "file", r.file)
	}
	r.modTime, r.size, r.pool = info.ModTime(), info.Size(), pool
	return pool, nil
}
