package htcep

import (
	"net/netip"
	"os"
	"strings"
	"unicode/utf8"
)

// ReadText is the text of a UTF-8 file, with the line ends "\r\n" and "\r"
// read as "\n", and whether it could be read. A file that is not UTF-8 cannot
// be read.
func ReadText(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(b) {
		return "", false
	}
	return strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\r", "\n"), true
}

// BlockedNetworksAt is BlockedNetworks with the guard's report at another
// path, as in a container that has a copy of it.
func BlockedNetworksAt(report string) ([]netip.Prefix, bool) {
	text, _ := Read(report)
	return blockedIn(text, Uptime())
}
