package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var artifactNameRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ArtifactBoard manages versioned markdown/text artifacts inside runs/<run_id>/artifacts/.
type ArtifactBoard struct {
	mu  sync.Mutex
	dir string
}

type artifactIndexFile struct {
	Artifacts map[string]ArtifactMeta `json:"artifacts"`
}

func newArtifactBoard(dir string) *ArtifactBoard {
	return &ArtifactBoard{dir: dir}
}

// NormalizeArtifactName validates and canonicalizes an artifact filename (defaulting extensionless names to .md).
func NormalizeArtifactName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("%w: empty artifact name", ErrInvalidArtifact)
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("%w: path traversal characters in %q", ErrInvalidArtifact, raw)
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return "", fmt.Errorf("%w: reserved prefix in %q", ErrInvalidArtifact, raw)
	}
	if filepath.Ext(name) == "" {
		name += ".md"
	}
	if !artifactNameRegex.MatchString(name) {
		return "", fmt.Errorf("%w: %q must match %s", ErrInvalidArtifact, raw, artifactNameRegex.String())
	}
	return name, nil
}

func (b *ArtifactBoard) indexPath() string {
	return filepath.Join(b.dir, "_index.json")
}

func (b *ArtifactBoard) loadIndexLocked() (artifactIndexFile, error) {
	idx := artifactIndexFile{Artifacts: make(map[string]ArtifactMeta)}
	data, err := os.ReadFile(b.indexPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return idx, nil
		}
		return idx, fmt.Errorf("read artifact index: %w", err)
	}
	if err := json.Unmarshal(data, &idx); err != nil {
		return idx, fmt.Errorf("parse artifact index: %w", err)
	}
	if idx.Artifacts == nil {
		idx.Artifacts = make(map[string]ArtifactMeta)
	}
	return idx, nil
}

func (b *ArtifactBoard) saveIndexLocked(idx artifactIndexFile) error {
	return writeJSONAtomic(b.indexPath(), idx, 0o644)
}

// WriteArtifact atomically writes or appends an artifact with optional CAS optimistic locking on expectedRevision.
func (b *ArtifactBoard) WriteArtifact(name, summary, content, mode string, expectedRevision *int) (ArtifactMeta, error) {
	return b.WriteArtifactBy("", name, summary, content, mode, expectedRevision)
}

// WriteArtifactBy atomically writes or appends an artifact with author attribution and optional CAS expectedRevision.
func (b *ArtifactBoard) WriteArtifactBy(author, name, summary, content, mode string, expectedRevision *int) (ArtifactMeta, error) {
	cleanName, err := NormalizeArtifactName(name)
	if err != nil {
		return ArtifactMeta{}, err
	}

	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "overwrite"
	}
	if mode != "overwrite" && mode != "append" {
		return ArtifactMeta{}, fmt.Errorf("unsupported artifact write mode %q (expected overwrite or append)", mode)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if err := os.MkdirAll(b.dir, 0o755); err != nil {
		return ArtifactMeta{}, fmt.Errorf("create artifacts dir: %w", err)
	}

	idx, err := b.loadIndexLocked()
	if err != nil {
		return ArtifactMeta{}, err
	}

	currentMeta, exists := idx.Artifacts[cleanName]
	currentRev := 0
	if exists {
		currentRev = currentMeta.Revision
	}

	if expectedRevision != nil && *expectedRevision != currentRev {
		return ArtifactMeta{}, fmt.Errorf("%w: artifact %q is at revision %d, expected %d", ErrRevisionConflict, cleanName, currentRev, *expectedRevision)
	}

	targetPath := filepath.Join(b.dir, cleanName)
	normalizedContent := strings.ReplaceAll(content, "\r\n", "\n")

	finalContent := normalizedContent
	if mode == "append" && exists {
		existingBytes, readErr := os.ReadFile(targetPath)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return ArtifactMeta{}, fmt.Errorf("read existing artifact %s: %w", cleanName, readErr)
		}
		existingStr := string(existingBytes)
		if existingStr != "" {
			if !strings.HasSuffix(existingStr, "\n") && !strings.HasPrefix(normalizedContent, "\n") {
				finalContent = existingStr + "\n" + normalizedContent
			} else {
				finalContent = existingStr + normalizedContent
			}
		}
	}

	if err := writeBytesAtomic(targetPath, []byte(finalContent), 0o644); err != nil {
		return ArtifactMeta{}, err
	}

	effectiveSummary := strings.TrimSpace(summary)
	if effectiveSummary == "" && exists {
		effectiveSummary = currentMeta.Summary
	}

	newMeta := ArtifactMeta{
		Name:      cleanName,
		Summary:   effectiveSummary,
		Revision:  currentRev + 1,
		Author:    author,
		SizeBytes: len(finalContent),
		UpdatedAt: time.Now().UTC(),
	}
	idx.Artifacts[cleanName] = newMeta
	if err := b.saveIndexLocked(idx); err != nil {
		return ArtifactMeta{}, err
	}
	return newMeta, nil
}

// ReadArtifact reads an artifact's content and current revision metadata.
func (b *ArtifactBoard) ReadArtifact(name string) (Artifact, error) {
	cleanName, err := NormalizeArtifactName(name)
	if err != nil {
		return Artifact{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	idx, err := b.loadIndexLocked()
	if err != nil {
		return Artifact{}, err
	}

	targetPath := filepath.Join(b.dir, cleanName)
	data, err := os.ReadFile(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Artifact{}, fmt.Errorf("%w: artifact %q", ErrNotFound, cleanName)
		}
		return Artifact{}, fmt.Errorf("read artifact %s: %w", cleanName, err)
	}

	meta, exists := idx.Artifacts[cleanName]
	if !exists {
		info, _ := os.Stat(targetPath)
		updatedAt := time.Now().UTC()
		if info != nil {
			updatedAt = info.ModTime().UTC()
		}
		meta = ArtifactMeta{
			Name:      cleanName,
			Revision:  1,
			SizeBytes: len(data),
			UpdatedAt: updatedAt,
		}
	}

	return Artifact{
		ArtifactMeta: meta,
		Content:      string(data),
	}, nil
}

// ListArtifacts returns metadata for all artifacts on the board sorted by name.
func (b *ArtifactBoard) ListArtifacts() ([]ArtifactMeta, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	idx, err := b.loadIndexLocked()
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(idx.Artifacts))
	for name := range idx.Artifacts {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]ArtifactMeta, 0, len(names))
	for _, name := range names {
		out = append(out, idx.Artifacts[name])
	}
	return out, nil
}
