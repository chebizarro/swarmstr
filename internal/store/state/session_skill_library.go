package state

import "fmt"

// SkillLibrarySelection is an exact immutable revision, intentionally not an
// agent-wide skill enable flag. AttachedBy is private admission evidence.
type SkillLibrarySelection struct {
	SkillID    string `json:"skill_id"`
	Revision   string `json:"revision"`
	AttachedBy string `json:"attached_by"`
}

func (s *SessionStore) UpdateSkillLibrarySelections(key, id string, update func([]SkillLibrarySelection) ([]SkillLibrarySelection, error)) error {
	return s.mutateEntryAndJournal(key, func(e *SessionEntry) error {
		if id == "" || e.SessionID != id || e.Archived {
			return fmt.Errorf("invalid request: session changed before skill activation")
		}
		next, err := update(e.SkillLibrarySelections)
		if err != nil {
			return err
		}
		e.SkillLibrarySelections = next
		return nil
	})
}
