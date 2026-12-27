package preparejob

import (
	"net/url"
	"strings"
)

// imageFile is the name of the file that HTCondor transferred an image to:
// the last part of the path of its URL, or of the path that it is, as
// written.
func imageFile(image string) string {
	if u, err := url.Parse(image); err == nil && u.Opaque != "" {
		image = u.Opaque
	} else {
		image, _, _ = strings.Cut(image, "#")
		image, _, _ = strings.Cut(image, "?")
	}
	return image[strings.LastIndexByte(image, '/')+1:]
}
