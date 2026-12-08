package sessionarchive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
)

// Journal records are immutable, exclusively created, flushed files. A partial
// file is an explicit recovery hold; it is never overwritten or guessed away.
type journal struct {
	directory string
	identity  os.FileInfo
}

func openJournal(directory, dataDir string) (*journal, error) {
	if !filepath.IsAbs(directory) {
		return nil, fmt.Errorf("journal must be an explicit absolute private directory")
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("journal directory must already exist with private permissions")
	}
	real, err := filepath.EvalSymlinks(directory)
	if err != nil || !samePath(real, directory) {
		return nil, fmt.Errorf("journal alias is not allowed")
	}
	rel, err := filepath.Rel(dataDir, directory)
	if err == nil && rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("journal must be outside the source data directory")
	}
	if err := validatePrivateJournalDirectory(directory); err != nil {
		return nil, err
	}
	return &journal{directory: directory, identity: info}, nil
}

func (j *journal) path(name string) string { return filepath.Join(j.directory, name+".json") }

func (j *journal) read(name string, out any) error {
	if err := j.checkIdentity(); err != nil {
		return err
	}
	path := j.path(name)
	if err := datadirlock.ValidateUniqueFile(path); err != nil {
		return err
	}
	if err := validatePrivateJournalDirectory(path); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (8<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 8<<20 {
		return fmt.Errorf("journal record exceeds the size limit")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return fmt.Errorf("journal record %s is incomplete or invalid: %w", name, err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("journal record %s has trailing data", name)
	}
	return nil
}

func (j *journal) write(name string, value any) (string, error) {
	if err := j.checkIdentity(); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	path := j.path(name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	if err := validatePrivateJournalDirectory(path); err != nil {
		_ = f.Close()
		return "", err
	}
	written, err := f.Write(data)
	if err == nil && written != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("journal flush failed; no new mutation is permitted: %w", err)
	}
	if err := syncJournalDirectory(j.directory); err != nil {
		return "", err
	}
	return path, nil
}

func (j *journal) checkIdentity() error {
	info, err := os.Lstat(j.directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !os.SameFile(j.identity, info) {
		return fmt.Errorf("private journal directory identity changed")
	}
	real, err := filepath.EvalSymlinks(j.directory)
	if err != nil || !samePath(real, j.directory) {
		return fmt.Errorf("private journal directory became an alias")
	}
	if err := validatePrivateJournalDirectory(j.directory); err != nil {
		return err
	}
	return nil
}
