package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestModelNoteLineEndings(t *testing.T) {
	w, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	note, err := w.UpsertModelNote(ModelNote{
		Backend: "agy", ModelID: "x",
		Strengths: "a\r\nb", Caveats: "c\rd", QuotaTips: "e\r\nf\ng",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Reload(); err != nil {
		t.Fatal(err)
	}
	notes := w.ModelNotes()
	if len(notes) != 1 {
		t.Fatalf("reloaded %d notes, want 1", len(notes))
	}
	for _, n := range []ModelNote{note, notes[0]} {
		if n.Strengths != "a\nb" || n.Caveats != "c\nd" || n.QuotaTips != "e\nf\ng" {
			t.Errorf("unexpected line endings: %#v", n)
		}
	}
}

func TestPortableModelNotes(t *testing.T) {
	home := t.TempDir()
	w, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ModelNotesFile)
	for _, n := range []ModelNote{
		{}, {Backend: "agy", ModelID: "x", RoleTags: []string{"UI"}},
		{Backend: "agy", ModelID: "x", RoleTags: []string{"ui", "ui"}},
		{Backend: "agy", ModelID: "x", Strengths: "sk-" + "12345678901234567890"},
		{Backend: "agy", ModelID: "x", QuotaTips: "/ho" + "me/test/private"},
	} {
		if _, err := w.UpsertModelNote(n); err == nil {
			t.Fatal("accepted invalid note")
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := w.UpsertModelNote(ModelNote{Backend: "agy", ModelID: fmt.Sprint(i), RoleTags: []string{"ui"}, Strengths: "<b>text</b>"})
			if err != nil || n.UpdatedAt.IsZero() {
				t.Error(n, err)
			}
			copy := w.ModelNotes()
			copy[0].RoleTags[0] = "modified"
		}()
	}
	wg.Wait()
	if err := w.Reload(); err != nil {
		t.Fatal(err)
	}
	if notes := w.ModelNotes(); len(notes) != 8 || notes[0].RoleTags[0] != "ui" {
		t.Fatal(notes)
	}
	for _, raw := range []string{"version: 2", "version: 1\r\nmodels: []\r\n", "version: 1\nunknown: []", "version: 1\nmodels: [{backend: agy, model_id: m, role_tags: [BAD]}]", "version: 1\n---\nversion: 1"} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if w.ValidateAll() == nil || w.Reload() == nil {
			t.Fatal("accepted", raw)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", path); err != nil {
		t.Skip(err)
	}
	if _, err := w.UpsertModelNote(ModelNote{Backend: "agy", ModelID: "x"}); err == nil {
		t.Fatal("accepted symlink")
	}
}
