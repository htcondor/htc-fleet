package runsif

import (
	"errors"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// schemes are those whose URLs may have parameters after a semicolon.
var schemes = []string{"", "ftp", "hdl", "prospero", "http", "imap", "https", "shttp", "rtsp", "rtspu", "sip", "sips", "mms",
	"sftp", "tel"}

const schemeChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+-."

var errIPv6 = errors.New("Invalid IPv6 URL") //nolint:staticcheck // as URLs are refused elsewhere

// urlPath is the path of a URL: what follows the scheme and the host, and
// comes before parameters, a query or a fragment. A text that is no URL is a
// path.
func urlPath(url string) (string, error) {
	url = strings.TrimLeft(url, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\t\n\x0b\x0c\r\x0e\x0f"+
		"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")
	url = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(url)
	scheme, netloc := "", ""
	if i := strings.IndexByte(url, ':'); i > 0 && strings.Trim(url[:i], schemeChars) == "" {
		scheme, url = strings.ToLower(url[:i]), url[i+1:]
	}
	if strings.HasPrefix(url, "//") {
		end := len(url)
		if i := strings.IndexAny(url[2:], "/?#"); i >= 0 {
			end = 2 + i
		}
		netloc, url = url[2:end], url[end:]
		open, closed := strings.Contains(netloc, "["), strings.Contains(netloc, "]")
		if open != closed {
			return "", errIPv6
		}
		if open {
			if err := checkBracketed(netloc); err != nil {
				return "", err
			}
		}
	}
	url, _, _ = strings.Cut(url, "#")
	url, _, _ = strings.Cut(url, "?")
	if err := checkNetloc(netloc); err != nil {
		return "", err
	}
	if slices.Contains(schemes, scheme) && strings.Contains(url, ";") {
		i := strings.IndexByte(url, ';')
		if slash := strings.LastIndexByte(url, '/'); slash >= 0 {
			if i = strings.IndexByte(url[slash:], ';'); i < 0 {
				return url, nil
			}
			i += slash
		}
		url = url[:i]
	}
	return url, nil
}

var future = regexp.MustCompile(`^v[a-fA-F0-9]+\..+$`)

// checkBracketed refuses a host in brackets that is not an IPv6 address.
func checkBracketed(netloc string) error {
	host := netloc[strings.LastIndexByte(netloc, '@')+1:]
	before, bracketed, open := strings.Cut(host, "[")
	if open {
		if before != "" {
			return errIPv6
		}
		var port string
		host, port, _ = strings.Cut(bracketed, "]")
		if port != "" && !strings.HasPrefix(port, ":") {
			return errIPv6
		}
	} else {
		host, _, _ = strings.Cut(host, ":")
	}
	if strings.HasPrefix(host, "v") {
		if !future.MatchString(host) {
			return errors.New("IPvFuture address is invalid")
		}
		return nil
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return errors.New(htcep.Quote(host) + " does not appear to be an IPv4 or IPv6 address")
	}
	if a.Is4() {
		return errors.New("An IPv4 address cannot be in brackets") //nolint:staticcheck // as URLs are refused elsewhere
	}
	return nil
}

// checkNetloc refuses a host that becomes another under NFKC normalization.
func checkNetloc(netloc string) error {
	ascii := true
	for i := 0; i < len(netloc); i++ {
		ascii = ascii && netloc[i] < 0x80
	}
	if ascii {
		return nil
	}
	n := strings.NewReplacer("@", "", ":", "", "#", "", "?", "").Replace(netloc)
	normal := norm.NFKC.String(n)
	if n == normal {
		return nil
	}
	if strings.ContainsAny(normal, "/?#@:") {
		return errors.New("netloc '" + netloc + "' contains invalid characters under NFKC normalization")
	}
	return nil
}
