package firewall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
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
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	argv := append([]string{"nft"}, args...)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return stdout.String(), nil
	case ctx.Err() == context.DeadlineExceeded:
		quoted := make([]string, len(argv))
		for i, a := range argv {
			quoted[i] = quote(a)
		}
		return "", fmt.Errorf("nft: Command '[%s]' timed out after %d seconds", strings.Join(quoted, ", "), int(nftTimeout.Seconds()))
	case errors.As(err, &exit):
		code := exit.ExitCode()
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = -int(ws.Signal())
		}
		text := []rune(strings.Join(fields(stderr.String()), " "))
		if len(text) > 500 {
			text = text[:500]
		}
		if len(text) == 0 {
			return "", fmt.Errorf("nft exited with %d", code)
		}
		return "", errors.New(string(text))
	case errors.Is(err, exec.ErrNotFound):
		return "", errors.New("nft: [Errno 2] No such file or directory: 'nft'")
	default:
		return "", fmt.Errorf("nft: %s", osError(err))
	}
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
