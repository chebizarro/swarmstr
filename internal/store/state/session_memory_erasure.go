package state

// ClearSessionMemoryProjections scrubs checkpoint/recall content without
// deleting the stable session identity used to resume the forget receipt.
// Advancing the revision fences already prepared compaction commits.
func (s *SessionStore) ClearSessionMemoryProjections(key, sessionID string) error {
	return s.mutateAndPersist(func(entries map[string]SessionEntry) error {
		entry, ok := entries[key]
		if !ok || entry.SessionID != sessionID {
			return ErrNotFound
		}
		entry.TranscriptRevision++
		entry.ActiveTranscriptLeafID = ""
		entry.TranscriptBranchHeads = nil
		entry.CompactionCheckpoints = nil
		entry.CompactionCount = 0
		entry.MemoryFlushAt = 0
		entry.MemoryFlushCount = 0
		entry.RecentMemoryRecall = nil
		entry.FileMemorySurfaced = nil
		entry.SessionMemoryFile = ""
		entry.SessionMemoryInitialized = false
		entry.SessionMemoryObservedChars = 0
		entry.SessionMemoryPendingChars = 0
		entry.SessionMemoryPendingToolCalls = 0
		entry.SessionMemoryLastEntryID = ""
		entry.SessionMemoryUpdatedAt = 0
		entry.TaskState = nil
		entries[key] = entry
		return nil
	})
}
