package firewall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// nftTimeout is how long nft may take.
const nftTimeout = 20 * time.Second

// nft runs nft, with input on its standard input if there is any. Its
// output, or an error that says what went wrong.
func nft(input *string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), nftTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nft", args...) // #nosec G204 -- the program's own arguments
	if input != nil {
		cmd.Stdin = strings.NewReader(*input)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	switch {
	case err == nil:
		return string(out), nil
	case ctx.Err() != nil:
		return "", fmt.Errorf("nft %s timed out after %v", strings.Join(args, " "), nftTimeout)
	}
	if text := []rune(strings.Join(strings.Fields(stderr.String()), " ")); len(text) > 0 {
		return "", errors.New(string(text[:min(len(text), 500)]))
	}
	return "", fmt.Errorf("nft: %w", err)
}

// Listed is the table as the kernel lists it, and false if it is not there.
func Listed() (string, bool) {
	out, err := nft(nil, "list", "table", "inet", Table)
	return out, err == nil
}

// Load loads the rules, with the nonce in the table's comment, and returns
// them as the kernel lists them once it does.
func Load(s *State, nonce string) (string, error) {
	comment := Comment + " " + nonce
	rules := Rules(s, comment)
	if _, err := nft(&rules, "-f", "-"); err != nil {
		return "", err
	}
	now, ok := Listed()
	if !ok || !strings.Contains(now, `comment "`+comment+`"`) {
		return "", errors.New("the rules were loaded but are not listed")
	}
	return now, nil
}
