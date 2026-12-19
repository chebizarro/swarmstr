package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"metiq/internal/store/state"
)

type LibrarySelection struct {
	ID       string  `json:"skillId"`
	Revision string  `json:"revision"`
	Name     string  `json:"name"`
	Owner    *string `json:"ownerProfileId"`
}
type LibrarySelected struct {
	LibrarySelection
	Slug        string `json:"slug"`
	Description string `json:"description"`
	OwnerLabel  string `json:"ownerLabel"`
}

func (l Library) ChangeSelections(a LibraryActor, current []state.SkillLibrarySelection, action, id, revision string) ([]state.SkillLibrarySelection, []LibrarySelection, error) {
	libraryLock.Lock()
	defer libraryLock.Unlock()
	if err := a.check(); err != nil {
		return nil, nil, err
	}
	db, err := l.index()
	if err != nil {
		return nil, nil, err
	}
	next := slices.Clone(current)
	switch action {
	case "detach":
		next = slices.DeleteFunc(next, func(s state.SkillLibrarySelection) bool { return s.SkillID == id })
	case "attach":
		row, ok := db[id]
		if !ok || !row.Entry.visible(a) || !row.Entry.Enabled {
			return nil, nil, fmt.Errorf("skill not found or disabled")
		}
		dir, rev, err := l.verified(row, revision)
		if err != nil {
			return nil, nil, err
		}
		sk, err := LoadSkillMD(filepath.Join(dir, "SKILL.md"))
		if err != nil || sk.Manifest.CommandDispatch != "" || (sk.Manifest.Enabled != nil && !*sk.Manifest.Enabled) {
			return nil, nil, fmt.Errorf("invalid request: library revision is not available for prompt activation")
		}
		next = slices.DeleteFunc(next, func(s state.SkillLibrarySelection) bool { return s.SkillID == id })
		if len(next) >= 64 {
			return nil, nil, fmt.Errorf("skill selection limit reached")
		}
		next = append(next, state.SkillLibrarySelection{SkillID: id, Revision: rev.Revision, AttachedBy: a.Profile})
	case "refresh":
		refreshed := make([]state.SkillLibrarySelection, 0, len(next))
		for _, pin := range next {
			if id != "" && pin.SkillID != id {
				refreshed = append(refreshed, pin)
				continue
			}
			row, ok := db[pin.SkillID]
			if !ok || !row.Entry.Enabled || !row.Entry.visible(LibraryActor{Profile: pin.AttachedBy}) {
				continue
			}
			// A restricted operator cannot refresh somebody else's private revision.
			if !row.Entry.visible(a) {
				refreshed = append(refreshed, pin)
				continue
			}
			dir, rev, err := l.verified(row, row.Entry.Revision)
			if err != nil {
				return nil, nil, err
			}
			sk, err := LoadSkillMD(filepath.Join(dir, "SKILL.md"))
			if err != nil || sk.Manifest.CommandDispatch != "" || (sk.Manifest.Enabled != nil && !*sk.Manifest.Enabled) {
				return nil, nil, fmt.Errorf("invalid request: library revision is not available for prompt activation")
			}
			refreshed = append(refreshed, state.SkillLibrarySelection{SkillID: pin.SkillID, Revision: rev.Revision, AttachedBy: pin.AttachedBy})
		}
		next = refreshed
	default:
		return nil, nil, fmt.Errorf("invalid session skill activation action")
	}
	selected := l.projectSelections(a, db, next)
	out := make([]LibrarySelection, 0, len(selected))
	for _, item := range selected {
		out = append(out, item.LibrarySelection)
	}
	return next, out, nil
}

func (l Library) projectSelections(a LibraryActor, db map[string]libraryIndexEntry, pins []state.SkillLibrarySelection) []LibrarySelected {
	out := make([]LibrarySelected, 0, len(pins))
	for _, pin := range pins {
		row, ok := db[pin.SkillID]
		if !ok || !row.Entry.Enabled || !row.Entry.visible(LibraryActor{Profile: pin.AttachedBy}) || !row.Entry.visible(a) {
			continue
		}
		for _, v := range row.Revisions {
			if v.Revision == pin.Revision {
				name := v.Name
				if name == "" {
					name = row.Entry.Slug
				}
				out = append(out, LibrarySelected{LibrarySelection: LibrarySelection{ID: pin.SkillID, Revision: pin.Revision, Name: name, Owner: row.Entry.Owner},
					Slug: row.Entry.Slug, Description: v.Description, OwnerLabel: row.Entry.project(a).OwnerLabel})
			}
		}
	}
	return out
}
func (l Library) Selections(a LibraryActor, pins []state.SkillLibrarySelection) ([]LibrarySelected, error) {
	libraryLock.Lock()
	defer libraryLock.Unlock()
	if err := a.check(); err != nil {
		return nil, err
	}
	db, err := l.index()
	if err != nil {
		return nil, err
	}
	return l.projectSelections(a, db, pins), nil
}

func (l Library) LoadSelections(pins []state.SkillLibrarySelection) ([]*Skill, error) {
	if len(pins) == 0 {
		return nil, nil
	}
	libraryLock.Lock()
	defer libraryLock.Unlock()
	db, err := l.index()
	if err != nil {
		return nil, err
	}
	var out []*Skill
	for _, pin := range pins {
		row, ok := db[pin.SkillID]
		if !ok || !row.Entry.Enabled || pin.AttachedBy == "" || !row.Entry.visible(LibraryActor{Profile: pin.AttachedBy}) {
			continue
		}
		dir, _, err := l.verified(row, pin.Revision)
		if err != nil {
			return nil, err
		}
		sk, err := LoadSkillMD(filepath.Join(dir, "SKILL.md"))
		if err != nil {
			return nil, err
		}
		sk.SkillKey = row.Entry.Slug
		if sk.Manifest.CommandDispatch != "" || (sk.Manifest.Enabled != nil && !*sk.Manifest.Enabled) {
			continue
		}
		out = append(out, sk)
	}
	return out, nil
}

// LibraryPromptEligible applies the ordinary skill catalog gates to a pinned
// manifest but does not import credential injection or automatic installs.
func LibraryPromptEligible(skill *Skill, cfg state.ConfigDoc) bool {
	config := configDocToMap(cfg)
	enabled := extractSkillConfigEntries(cfg)[normalizedSkillKey(skill.SkillKey)].Enabled
	if enabled != nil && !*enabled {
		return false
	}
	_, _, ok := EvaluateRequirements(skill.EffectiveRequirements(), RequirementEvalContext{
		HasBin:         BinExists,
		HasEnv:         func(k string) bool { return strings.TrimSpace(os.Getenv(k)) != "" },
		IsConfigTruthy: func(k string) bool { return isConfigPathTruthy(config, k) },
		CurrentOS:      runtimeOS(),
	})
	return ok && skill.IsEnabled()
}
