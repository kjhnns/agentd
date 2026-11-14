package runlog

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	rotationMaxBytes = 16 << 20
	rotationMaxAge   = 7 * 24 * time.Hour
)

// Rotate trims the main log before Open. Call only when no writer is active.
// Errors are logged; Open can still use the original file.
func Rotate(path string) {
	if err := rotate(path, time.Now(), retainRecords, os.Link); err != nil {
		log.Printf("runlog: rotation of %s failed: %v", path, err)
	}
}

func rotate(path string, now time.Time, write func(io.Writer, io.Reader, time.Time) error, link func(string, string) error) error {
	temp := path + ".rotate-tmp"
	defer os.Remove(temp)
	if err := repairTail(path); err != nil {
		return err
	}
	if err := os.Remove(temp); err != nil && !os.IsNotExist(err) {
		return err
	}
	src, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil || st.Size() <= rotationMaxBytes {
		return err
	}
	dst, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, st.Mode().Perm())
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := write(dst, src, now.Add(-rotationMaxAge)); err != nil {
		return err
	}
	if err := dst.Sync(); err != nil {
		return err
	}
	newStat, err := dst.Stat()
	if err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	archive := filepath.Join(filepath.Dir(path), strings.TrimSuffix(filepath.Base(path), ".jsonl")+"-"+now.UTC().Format("20060102-150405")+".jsonl")
	if err := link(path, archive); err != nil {
		if err := copyArchive(src, archive, st.Mode().Perm()); err != nil {
			return err
		}
	}
	// Persist the archive before replacing the live name.
	if err := dir.Sync(); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		// Restore the old file atomically if the replacement cannot be synced.
		if rollbackErr := os.Rename(archive, path); rollbackErr != nil {
			return fmt.Errorf("directory sync: %v; restore original: %w", err, rollbackErr)
		}
		if rollbackErr := dir.Sync(); rollbackErr != nil {
			return fmt.Errorf("directory sync: %v; sync restored original: %w", err, rollbackErr)
		}
		return err
	}
	log.Printf("runlog: rotated %s: old size=%d new size=%d archive=%s", path, st.Size(), newStat.Size(), archive)
	return nil
}

func copyArchive(src *os.File, path string, mode os.FileMode) (err error) {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() {
		dst.Close()
		if err != nil {
			os.Remove(path)
		}
	}()
	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	if err := dst.Sync(); err != nil {
		return err
	}
	return dst.Close()
}

func retainRecords(dst io.Writer, src io.Reader, cutoff time.Time) error {
	r := bufio.NewReader(src)
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF && len(line) == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		var rec struct {
			TS   string `json:"ts"`
			Type string `json:"type"`
		}
		decodeErr := json.Unmarshal(line, &rec)
		ts, timeErr := time.Parse(time.RFC3339Nano, rec.TS)
		if decodeErr != nil || timeErr != nil || !ts.Before(cutoff) || rec.Type == "session_create" || rec.Type == "conversation_start" {
			if _, err := dst.Write(line); err != nil {
				return err
			}
		}
	}
}
