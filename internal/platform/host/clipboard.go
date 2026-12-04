package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

var ErrClipboardUnavailable = errors.New("no clipboard command available")

type clipboardCommand struct {
	name string
	args []string
}

func Copy(ctx context.Context, text string) error {
	cmd, err := clipboardProcess(ctx, false)
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("copy clipboard: %w", err)
	}
	return nil
}

func Paste(ctx context.Context) (string, error) {
	cmd, err := clipboardProcess(ctx, true)
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("paste clipboard: %w", err)
	}
	return string(out), nil
}

func clipboardProcess(ctx context.Context, paste bool) (*exec.Cmd, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	choices, err := clipboardChoices(paste)
	if err != nil {
		return nil, err
	}
	for _, choice := range choices {
		path, err := exec.LookPath(choice.name)
		if err != nil {
			continue
		}
		cmd := exec.CommandContext(ctx, path, choice.args...)
		// Clipboard utilities may fork a server; inherited pipes must not outlive cancellation indefinitely.
		cmd.WaitDelay = time.Second
		return cmd, nil
	}
	return nil, fmt.Errorf("%w on %s", ErrClipboardUnavailable, runtime.GOOS)
}

func clipboardChoices(paste bool) ([]clipboardCommand, error) {
	switch runtime.GOOS {
	case "darwin":
		if paste {
			return []clipboardCommand{{name: "pbpaste"}}, nil
		}
		return []clipboardCommand{{name: "pbcopy"}}, nil
	case "linux":
		wayland := clipboardCommand{name: "wl-copy"}
		x11 := clipboardCommand{name: "xclip", args: []string{"-selection", "clipboard", "-i"}}
		if paste {
			wayland = clipboardCommand{name: "wl-paste", args: []string{"--no-newline"}}
			x11.args = []string{"-selection", "clipboard", "-o"}
		}
		if os.Getenv("WAYLAND_DISPLAY") == "" {
			return []clipboardCommand{x11, wayland}, nil
		}
		return []clipboardCommand{wayland, x11}, nil
	default:
		return nil, fmt.Errorf("clipboard on %s: %w", runtime.GOOS, ErrUnsupported)
	}
}
