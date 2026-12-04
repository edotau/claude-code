package textx

import (
	"fmt"
	"io"
	"os"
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

// interactive duplicates ansi.IsTTY on purpose: rank-0 packages import nothing internal, siblings included.
func interactive(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
