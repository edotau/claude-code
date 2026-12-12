package textx

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

// PrintSecrets shows value only on an interactive terminal (R14) so pipes, logs and transcripts get a size only.
func PrintSecrets(w io.Writer, label, value string) error {
	shown := value
	if !interactive(w) {
		shown = "[redacted: " + FormatByteCount(len(value)) + "]"
	}
	line := shown + "\n"
	if label != "" {
		line = label + ": " + line
	}
	if _, err := io.WriteString(w, line); err != nil {
		return fmt.Errorf("print secret %q: %w", label, err)
	}
	return nil
}

// interactive asks the kernel for terminal attributes: /dev/null and other character devices are not terminals.
func interactive(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && f != nil && IsTerminal(f.Fd())
}

// ReadSecretLine prompts on w and reads one line from terminal in with echo off; an interrupt restores echo first.
func ReadSecretLine(in *os.File, w io.Writer, prompt string) (string, error) {
	restore, err := echoOff(in.Fd())
	if err != nil {
		return "", fmt.Errorf("turn terminal echo off: %w", err)
	}
	defer restore()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	defer close(done)
	defer signal.Stop(sigs)
	go func() {
		select {
		case sig := <-sigs:
			restore()
			signal.Stop(sigs)
			if p, err := os.FindProcess(os.Getpid()); err == nil {
				_ = p.Signal(sig) // default action now applies, so the process ends as an interrupt would
			}
		case <-done:
		}
	}()
	if _, err := io.WriteString(w, prompt); err != nil {
		return "", fmt.Errorf("write prompt: %w", err)
	}
	line, err := readLine(in)
	_, _ = io.WriteString(w, "\n")
	return line, err
}

// readLine reads byte by byte so nothing past the newline is consumed from the descriptor.
func readLine(r io.Reader) (string, error) {
	var b strings.Builder
	var c [1]byte
	for {
		n, err := r.Read(c[:])
		if n == 1 && c[0] == '\n' {
			break
		}
		if n == 1 {
			b.WriteByte(c[0])
		}
		if errors.Is(err, io.EOF) && b.Len() > 0 {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read line: %w", err)
		}
	}
	return strings.TrimRight(b.String(), "\r"), nil
}
