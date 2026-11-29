// Package mediatype reads the media type of a CloudEvent's data, the same
// way for the CloudEvents ingress and the outbox relayer (SEMANTICS §3c,
// §3d).
package mediatype

import (
	"mime"
	"strings"
)

// Of is the media type of a content type, lowercased and without its
// parameters.
func Of(contentType string) string {
	if mediaType, _, err := mime.ParseMediaType(contentType); err == nil {
		return mediaType
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.ToLower(strings.TrimSpace(mediaType))
}

// IsJSON reports whether data of mediaType is JSON: */json or */*+json (the
// JSON format of CloudEvents, §3.1).
func IsJSON(mediaType string) bool {
	return strings.HasSuffix(mediaType, "/json") || strings.HasSuffix(mediaType, "+json")
}
