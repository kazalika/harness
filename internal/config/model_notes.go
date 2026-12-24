package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const ModelNotesFile = "model_notes.yaml"
const maxNotesSize = 1 << 20

type ModelNote struct {
	Backend   string    `json:"backend" yaml:"backend"`
	ModelID   string    `json:"model_id" yaml:"model_id"`
	RoleTags  []string  `json:"role_tags" yaml:"role_tags"`
	Strengths string    `json:"strengths" yaml:"strengths"`
	Caveats   string    `json:"caveats" yaml:"caveats"`
	QuotaTips string    `json:"quota_tips" yaml:"quota_tips"`
	UpdatedAt time.Time `json:"updated_at" yaml:"updated_at,omitempty"`
}

type modelNotes struct {
	Version int         `yaml:"version"`
	Models  []ModelNote `yaml:"models"`
}

var roleTag = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

func (n ModelNote) validate() error {
	if !roleTag.MatchString(n.Backend) || strings.TrimSpace(n.ModelID) == "" || strings.TrimSpace(n.ModelID) != n.ModelID || len(n.ModelID) > 200 || strings.ContainsAny(n.ModelID, "\x00\r\n\t") {
		return errors.New("invalid backend or model_id")
	}
	if len(n.RoleTags) > 32 || len(n.Strengths) > 8192 || len(n.Caveats) > 8192 || len(n.QuotaTips) > 8192 {
		return errors.New("model note too large")
	}
	for i, tag := range n.RoleTags {
		if !roleTag.MatchString(tag) || slices.Contains(n.RoleTags[:i], tag) {
			return errors.New("role_tags must be distinct lowercase slugs of 1–32 characters")
		}
	}
	for _, v := range []string{n.ModelID, n.Strengths, n.Caveats, n.QuotaTips} {
		if len(scanPortableContent(ModelNotesFile, []byte(v), true)) != 0 {
			return errors.New("model notes must be portable and free of secrets")
		}
	}
	return nil
}

func readModelNotes(home string) ([]ModelNote, error) {
	path := filepath.Join(home, ModelNotesFile)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxNotesSize {
		return nil, errors.New("model_notes.yaml must be a regular file up to 1 MiB")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc modelNotes
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if len(scanPortableContent(ModelNotesFile, raw, true)) > 0 || dec.Decode(&doc) != nil || doc.Version != 1 || dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid model_notes.yaml (expected a single portable version 1 document)")
	}
	seen := map[[2]string]bool{}
	for _, n := range doc.Models {
		if err := n.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", ModelNotesFile, err)
		}
		k := [2]string{n.Backend, n.ModelID}
		if seen[k] {
			return nil, errors.New("duplicate model in model_notes.yaml")
		}
		seen[k] = true
	}
	return doc.Models, nil
}

func (w *Workspace) ModelNotes() []ModelNote {
	w.mu.RLock()
	defer w.mu.RUnlock()
	notes := slices.Clone(w.notes)
	for i := range notes {
		notes[i].RoleTags = slices.Clone(notes[i].RoleTags)
	}
	return notes
}

// UpsertModelNote reloads just this document under the workspace lock, preserving
// unrelated edits and publishing the new snapshot only after atomic rename.
func (w *Workspace) UpsertModelNote(n ModelNote) (ModelNote, error) {
	n.Strengths = normalizeLF(n.Strengths)
	n.Caveats = normalizeLF(n.Caveats)
	n.QuotaTips = normalizeLF(n.QuotaTips)
	if err := n.validate(); err != nil {
		return ModelNote{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	notes, err := readModelNotes(w.HomeDir)
	if err != nil {
		return ModelNote{}, err
	}
	n.UpdatedAt = time.Now().UTC()
	i := slices.IndexFunc(notes, func(v ModelNote) bool { return v.Backend == n.Backend && v.ModelID == n.ModelID })
	if i < 0 {
		i = len(notes)
		notes = append(notes, ModelNote{})
	}
	notes[i] = n
	notes[i].RoleTags = slices.Clone(n.RoleTags)
	raw, err := yaml.Marshal(modelNotes{1, notes})
	if err != nil {
		return ModelNote{}, err
	}
	if len(raw) > maxNotesSize || len(scanPortableContent(ModelNotesFile, raw, true)) > 0 {
		return ModelNote{}, errors.New("invalid or oversized model notes")
	}
	if err := writeAtomicLF(filepath.Join(w.HomeDir, ModelNotesFile), string(raw), 0600); err != nil {
		return ModelNote{}, err
	}
	w.notes = notes
	return n, nil
}
