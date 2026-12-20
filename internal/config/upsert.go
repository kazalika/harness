package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// NormalizeEntityKind canonicalizes singular/plural entity kind names.
func NormalizeEntityKind(kind string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "persona", "personas":
		return KindPersona, nil
	case "skill", "skills":
		return KindSkill, nil
	case "team", "teams":
		return KindTeam, nil
	default:
		return "", fmt.Errorf("unsupported entity kind %q (expected persona, skill, or team)", kind)
	}
}

// UpsertEntity safely validates, normalizes to LF, and atomically writes a persona, skill, or team into $HARNESS_HOME.
func (w *Workspace) UpsertEntity(kind, id, rawContent string) (string, error) {
	canonicalKind, err := NormalizeEntityKind(kind)
	if err != nil {
		return "", err
	}
	if err := ValidateEntityID(id); err != nil {
		return "", err
	}
	if strings.TrimSpace(rawContent) == "" {
		return "", fmt.Errorf("entity content must not be empty")
	}

	normalized := normalizeLF(rawContent)
	if !strings.HasSuffix(normalized, "\n") {
		normalized += "\n"
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	activePS := w.effectiveProfileSetLocked("")

	switch canonicalKind {
	case KindPersona:
		targetPath := filepath.Join(w.HomeDir, "personas", id+".md")
		if portIssues := scanPortableContent(targetPath, []byte(normalized), false); len(portIssues) > 0 {
			return "", &ValidationError{Issues: portIssues}
		}
		p, err := ParsePersona(id, normalized, targetPath)
		if err != nil {
			return "", fmt.Errorf("parse persona %q: %w", id, err)
		}
		if issues := w.validatePersonaLocked(id, p, activePS); len(issues) > 0 {
			return "", &ValidationError{Issues: issues}
		}
		if err := writeAtomicLF(targetPath, normalized, 0o644); err != nil {
			return "", err
		}
		w.Personas[id] = p
		return targetPath, nil

	case KindSkill:
		skillDir := filepath.Join(w.HomeDir, "skills", id)
		targetPath := filepath.Join(skillDir, "SKILL.md")
		if portIssues := scanPortableContent(targetPath, []byte(normalized), false); len(portIssues) > 0 {
			return "", &ValidationError{Issues: portIssues}
		}
		s, err := ParseSkill(id, normalized, skillDir, targetPath)
		if err != nil {
			return "", fmt.Errorf("parse skill %q: %w", id, err)
		}
		if issues := w.validateSkillLocked(id, s); len(issues) > 0 {
			return "", &ValidationError{Issues: issues}
		}
		if err := writeAtomicLF(targetPath, normalized, 0o644); err != nil {
			return "", err
		}
		w.Skills[id] = s
		return targetPath, nil

	case KindTeam:
		targetPath := filepath.Join(w.HomeDir, "teams", id+".yaml")
		if portIssues := scanPortableContent(targetPath, []byte(normalized), false); len(portIssues) > 0 {
			return "", &ValidationError{Issues: portIssues}
		}
		t, err := ParseTeam(id, normalized, targetPath)
		if err != nil {
			return "", fmt.Errorf("parse team %q: %w", id, err)
		}
		if issues := w.validateTeamLocked(id, t, activePS); len(issues) > 0 {
			return "", &ValidationError{Issues: issues}
		}
		if err := writeAtomicLF(targetPath, normalized, 0o644); err != nil {
			return "", err
		}
		w.Teams[id] = t
		return targetPath, nil

	default:
		return "", fmt.Errorf("unsupported entity kind %q", canonicalKind)
	}
}

// entityPathLocked returns the actual loaded path (teams may also use .yml).
func (w *Workspace) entityPathLocked(kind, id string) (string, error) {
	if err := ValidateEntityID(id); err != nil {
		return "", err
	}
	switch kind {
	case KindPersona:
		if p := w.Personas[id]; p != nil {
			return p.FilePath, nil
		}
	case KindSkill:
		if s := w.Skills[id]; s != nil {
			return s.FilePath, nil
		}
	case KindTeam:
		if t := w.Teams[id]; t != nil {
			return t.FilePath, nil
		}
	}
	return "", fmt.Errorf("%s %q not found", kind, id)
}

// GetEntityRaw reads the original source including YAML frontmatter.
func (w *Workspace) GetEntityRaw(kind, id string) (content string, path string, err error) {
	kind, err = NormalizeEntityKind(kind)
	if err != nil {
		return "", "", err
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	path, err = w.entityPathLocked(kind, id)
	if err != nil {
		return "", "", err
	}
	data, err := os.ReadFile(path)
	return string(data), path, err
}

// DeleteEntity removes an unreferenced definition and, for a skill, its bundled files.
func (w *Workspace) DeleteEntity(kind, id string) error {
	kind, err := NormalizeEntityKind(kind)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	path, err := w.entityPathLocked(kind, id)
	if err != nil {
		return err
	}
	var teams, personas []string
	for tid, team := range w.Teams {
		for _, m := range team.Members {
			if (kind == KindPersona && m.Persona == id) || (kind == KindSkill && slices.Contains(m.Skills, id)) {
				teams = append(teams, tid)
				break
			}
		}
	}
	if len(teams) > 0 {
		slices.Sort(teams)
		return fmt.Errorf("cannot delete %s %q: referenced by team(s): %s", kind, id, strings.Join(teams, ", "))
	}
	if kind == KindSkill {
		for pid, p := range w.Personas {
			if slices.Contains(p.SuggestedSkills, id) {
				personas = append(personas, pid)
			}
		}
		if len(personas) > 0 {
			slices.Sort(personas)
			return fmt.Errorf("cannot delete skill %q: referenced by persona(s): %s", id, strings.Join(personas, ", "))
		}
		if err := os.RemoveAll(filepath.Join(w.HomeDir, "skills", id)); err != nil {
			return err
		}
		delete(w.Skills, id)
		return nil
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if kind == KindTeam {
		delete(w.Teams, id)
	} else {
		delete(w.Personas, id)
	}
	return nil
}
