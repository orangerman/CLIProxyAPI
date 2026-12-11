package usagehistory

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

func writeAtomic(path string, write func(io.Writer) error) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".usage-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = write(file)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// When both copies exist (e.g. after interruption), the plain journal is authoritative.
func (s *Store) restoreArchivedDay(path string) error {
	if _, err := os.Stat(path + ".gz"); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		file, err := os.Open(path + ".gz")
		if err != nil {
			return err
		}
		defer file.Close()
		reader, err := gzip.NewReader(file)
		if err != nil {
			return err
		}
		defer reader.Close()
		if err = writeAtomic(path, func(w io.Writer) error { _, err := io.Copy(w, reader); return err }); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return os.Remove(path + ".gz")
}

func (s *Store) archiveBefore(cutoff time.Time) error {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		date, err := time.Parse(time.DateOnly, strings.TrimSuffix(entry.Name(), ".jsonl"))
		if err != nil || !date.AddDate(0, 0, 1).Before(cutoff) {
			continue
		}
		if err = s.archiveDay(filepath.Join(s.dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) archiveDay(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return err
	}
	digest := sha256.New()
	err = writeAtomic(path+".gz", func(w io.Writer) error {
		zip := gzip.NewWriter(w)
		_, err := io.Copy(zip, io.TeeReader(f, digest))
		return errors.Join(err, zip.Close())
	})
	if err != nil {
		return err
	}
	compressed, err := os.Open(path + ".gz")
	if err != nil {
		return err
	}
	defer compressed.Close()
	reader, err := gzip.NewReader(compressed)
	if err != nil {
		return err
	}
	defer reader.Close()
	verify := sha256.New()
	if _, err = io.Copy(verify, reader); err != nil {
		return err
	}
	if !bytes.Equal(verify.Sum(nil), digest.Sum(nil)) {
		return errors.New("usage archive verification failed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	after, err := os.Stat(path)
	if err != nil {
		return err
	}
	if sameFile(before, after) {
		return os.Remove(path)
	}
	return nil
}

func sameFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (s *Store) openDay(date string) (*os.File, os.FileInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := filepath.Join(s.dir, date+".jsonl")
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		file, err = os.Open(path + ".gz")
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	return file, info, nil
}

func scanDay(ctx context.Context, file *os.File, size int64, visit func(journalRecord)) (int64, error) {
	var reader io.Reader = io.NewSectionReader(file, 0, size)
	if strings.HasSuffix(file.Name(), ".gz") {
		zip, err := gzip.NewReader(reader)
		if err != nil {
			return 0, err
		}
		defer zip.Close()
		reader = zip
	}
	lines := bufio.NewReaderSize(reader, 64*1024)
	var skipped int64
	for {
		if err := ctx.Err(); err != nil {
			return skipped, err
		}
		line, err := lines.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			skipped++
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = lines.ReadSlice('\n')
			}
		} else if len(line) > 0 {
			var record journalRecord
			if json.Unmarshal(line, &record) != nil || record.Timestamp.IsZero() || record.Model == "" || !record.Tokens.Valid() {
				skipped++
			} else {
				visit(record)
			}
		}
		if errors.Is(err, io.EOF) {
			return skipped, nil
		}
		if err != nil {
			return skipped, err
		}
	}
}
