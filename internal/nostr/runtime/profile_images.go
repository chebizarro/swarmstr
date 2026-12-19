package runtime

import (
	"slices"

	"fiatjaf.com/nostr"
	"metiq/internal/nostr/metadata"
)

// profileImageTags preserves the entire wire tag, including repeated fallback fields.
func profileImageTags(tags nostr.Tags, picture, banner string) nostr.Tags {
	var out nostr.Tags
	for _, tag := range tags {
		if len(tag) == 0 || tag[0] != "imeta" {
			continue
		}
		url := nostrmeta.ParseImetaTag(tag)["url"]
		if url != "" && (url == picture || url == banner) {
			out = append(out, slices.Clone(tag))
		}
	}
	return out
}
