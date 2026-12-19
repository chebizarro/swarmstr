package methods

import "slices"

const (
	MethodTranscriptsList   = "transcripts.list"
	MethodTranscriptsGet    = "transcripts.get"
	MethodTranscriptsExport = "transcripts.export"
	MethodTranscriptsStatus = "transcripts.status"
)

var meetingTranscriptMethods = []string{
	MethodTranscriptsList, MethodTranscriptsGet, MethodTranscriptsExport, MethodTranscriptsStatus,
}

func IsMeetingTranscriptMethod(name string) bool {
	return slices.Contains(meetingTranscriptMethods, name)
}

// WithMeetingTranscriptMethods extends a catalog for a gateway with an archive.
// Parity generation uses it to count the opt-in implementation.
func WithMeetingTranscriptMethods(names []string) []string {
	return append(names, meetingTranscriptMethods...)
}
