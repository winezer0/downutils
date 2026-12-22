package downutils

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	resumeMetadataSuffix      = ".meta"
	resumeMetadataLimit       = 32 << 10
	resumeMetadataTempPattern = ".resume-*.tmp"
	errResumePath             = "resume path is not a regular file"
	errResumeMetadataSize     = "resume metadata exceeds size limit"
)

// The on-disk file length is authoritative, including after process interruption.
// Metadata is published before body bytes and removed before replacing a partial.
type resumeMetadata struct {
	URL         string `json:"url"`
	ResourceURL string `json:"resource_url"`
	ETag        string `json:"etag"`
	Total       int64  `json:"total"`
}

func readResumeMetadata(partial, source string) (resumeMetadata, int64, error) {
	info, err := os.Lstat(partial)
	if err != nil {
		return resumeMetadata{}, 0, err
	}
	if !info.Mode().IsRegular() {
		return resumeMetadata{}, 0, errors.New(errResumePath)
	}
	metaInfo, err := os.Lstat(partial + resumeMetadataSuffix)
	if err != nil {
		return resumeMetadata{}, 0, err
	}
	if !metaInfo.Mode().IsRegular() {
		return resumeMetadata{}, 0, errors.New(errResumePath)
	}
	if metaInfo.Size() > resumeMetadataLimit {
		return resumeMetadata{}, 0, errors.New(errResumeMetadataSize)
	}
	file, err := os.Open(partial + resumeMetadataSuffix)
	if err != nil {
		return resumeMetadata{}, 0, err
	}
	defer file.Close()
	var meta resumeMetadata
	if err := json.NewDecoder(io.LimitReader(file, resumeMetadataLimit)).Decode(&meta); err != nil {
		return meta, 0, err
	}
	if meta.URL != source || meta.ResourceURL == "" || !strongETag(meta.ETag) || info.Size() <= 0 || info.Size() >= meta.Total {
		return meta, 0, nil
	}
	return meta, info.Size(), nil
}

func writeResumeMetadata(partial string, meta resumeMetadata) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if len(data) > resumeMetadataLimit {
		return errors.New(errResumeMetadataSize)
	}
	file, err := os.CreateTemp(filepath.Dir(partial), resumeMetadataTempPattern)
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return replaceFile(name, partial+resumeMetadataSuffix)
}

func discardResumeMetadata(partial string) error {
	err := os.Remove(partial + resumeMetadataSuffix)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func discardPartial(partial string) error {
	// Invalidate identity first: a crash must never pair new bytes with old identity.
	if err := discardResumeMetadata(partial); err != nil {
		return err
	}
	err := os.Remove(partial)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("remove partial download: %w", err)
	}
	return nil
}
