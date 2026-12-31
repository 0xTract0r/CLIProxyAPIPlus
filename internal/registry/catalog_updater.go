package registry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	log "github.com/sirupsen/logrus"
)

const maxCatalogSize = 8 << 20

type catalogUpdater struct {
	filename string
	label    string
	restore  func([]byte, string) error
	// A successful refresh returns the validated snapshot, even if unchanged.
	refresh func(context.Context, string) []byte
}

// PrepareModelCatalogs runs in a one-shot process before replacing the server.
// A valid on-disk catalog is sufficient even during an extended network outage.
func PrepareModelCatalogs(ctx context.Context, dir string) error {
	for _, u := range []catalogUpdater{modelCatalog, clientCatalog} {
		path := filepath.Join(dir, u.filename)
		if data, _ := u.restoreSnapshot(path); data != nil {
			continue
		}
		data := u.refresh(ctx, "preflight "+u.label)
		if data == nil {
			return fmt.Errorf("%s: no valid snapshot or remote response", u.filename)
		}
		if err := persistCatalog(path, nil, data); err != nil {
			return err
		}
	}
	return nil
}

func (u catalogUpdater) start(ctx context.Context, dir string) {
	var path string
	var previous []byte
	var delay time.Duration
	if dir != "" {
		path = filepath.Join(dir, u.filename)
		previous, delay = u.restoreSnapshot(path)
	}
	go u.run(ctx, path, previous, delay)
}

func (u catalogUpdater) restoreSnapshot(path string) ([]byte, time.Duration) {
	for _, candidate := range []string{path, path + ".bak"} {
		data, checked, err := u.load(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			log.Warnf("registry: ignoring invalid %s cache: %v", filepath.Base(candidate), err)
			continue
		}
		// A snapshot never expires. Its mtime only schedules the next check.
		// Give outbound networking time to settle on stale or backup restores.
		delay := time.Minute
		if age := time.Since(checked); candidate == path && age >= 0 {
			delay = max(delay, modelsRefreshInterval-age)
		}
		log.Infof("registry: restored %s from disk, refreshing in %s", filepath.Base(candidate), delay)
		return data, delay
	}
	return nil, 0
}

func (u catalogUpdater) load(path string) ([]byte, time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	data, err := readCatalog(f)
	if err != nil {
		return nil, time.Time{}, err
	}
	return data, info.ModTime(), u.restore(data, "cache")
}

// Each catalog has one serial loop. Back off on either startup or periodic
// failure, returning to the normal cadence only after a validated response.
func (u catalogUpdater) run(ctx context.Context, path string, previous []byte, delay time.Duration) {
	label := "startup " + u.label
	retry := 5 * time.Second
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		snapshot := u.refresh(ctx, label)
		if snapshot == nil {
			delay = retry
			retry = min(2*retry, 5*time.Minute)
			log.Infof("%s: retrying in %s", label, delay)
			continue
		}
		if path != "" {
			if err := persistCatalog(path, previous, snapshot); err != nil {
				log.Warnf("registry: cannot persist %s; using in-memory catalog: %v", u.filename, err)
			} else {
				previous = snapshot
			}
		}
		label = "periodic " + u.label
		delay = modelsRefreshInterval
		retry = 5 * time.Second
	}
}

func readCatalog(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxCatalogSize+1))
	if len(data) > maxCatalogSize {
		return nil, fmt.Errorf("catalog exceeds %d bytes", maxCatalogSize)
	}
	return data, err
}

// Only rotate validated bytes held by this process, never a corrupt primary.
// On unchanged content only advance the last successful check time.
func persistCatalog(path string, previous, snapshot []byte) error {
	if bytes.Equal(previous, snapshot) {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(snapshot)) {
			data, readErr := os.ReadFile(path)
			if readErr == nil && bytes.Equal(data, snapshot) {
				now := time.Now()
				return os.Chtimes(path, now, now)
			}
		}
	}
	if previous == nil {
		previous = snapshot
	}
	if err := saveCatalog(path+".bak", previous); err != nil {
		return err
	}
	return saveCatalog(path, snapshot)
}

func saveCatalog(path string, data []byte) error {
	if len(data) > maxCatalogSize {
		return fmt.Errorf("snapshot exceeds %d bytes", maxCatalogSize)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".refresh-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Avoid logging proxy credentials or arbitrary redirect URLs on connection errors.
func logCatalogFailure(source string, err error) {
	var dns *net.DNSError
	var network net.Error
	reason := fmt.Sprintf("%T", err)
	switch {
	case errors.As(err, &dns):
		reason = "DNS"
	case errors.As(err, &network) && network.Timeout():
		reason = "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		reason = "EOF"
	}
	log.Infof("registry: fetch failed from %s (%s)", source, reason)
}
