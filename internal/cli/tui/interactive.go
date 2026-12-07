package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// DetailFunc returns a live text preview for the dispatch identified by id.
type DetailFunc func(id string) string

type navKey int

const (
	keyNone navKey = iota
	keyUp
	keyDown
	keyToggle
	keyRefresh
	keyQuit
)

type interactiveState struct {
	selected int
	followID string
	snap     Snapshot
}

// RunInteractive runs the dashboard with keyboard navigation, live output following, and q/Esc exit.
func (d *Dashboard) RunInteractive(
	ctx context.Context, in io.Reader, interval time.Duration, fetchFn FetchFunc, detailFn DetailFunc,
) error {
	if fetchFn == nil {
		return ErrNilFetch
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = defaultInterval
	}
	inFile, ok := in.(*os.File)
	restore, rawOK := makeRaw(inFile)
	if !ok || !rawOK {
		return d.Run(ctx, interval, fetchFn)
	}
	defer restore()
	scr := d.screen()
	_ = scr.EnterAltScreen()
	_ = scr.HideCursor()
	defer func() {
		_ = scr.ShowCursor()
		_ = scr.ExitAltScreen()
	}()
	return d.interactiveLoop(ctx, inFile, interval, fetchFn, detailFn)
}

func (d *Dashboard) interactiveLoop(
	ctx context.Context, in *os.File, interval time.Duration, fetchFn FetchFunc, detailFn DetailFunc,
) error {
	keys := make(chan navKey, 16)
	go readNavKeys(in, keys)
	state := &interactiveState{}
	if err := d.refreshInteractive(ctx, state, fetchFn, detailFn); err != nil {
		return err
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case k, ok := <-keys:
			if !ok || k == keyQuit {
				return nil
			}
			if handleNavKey(k, state) {
				if err := d.refreshInteractive(ctx, state, fetchFn, detailFn); err != nil {
					return err
				}
			} else if err := d.drawInteractive(state, detailFn); err != nil {
				return err
			}
		case <-ticker.C:
			if err := d.refreshInteractive(ctx, state, fetchFn, detailFn); err != nil {
				return err
			}
		}
	}
}

func handleNavKey(k navKey, state *interactiveState) (needsFetch bool) {
	ids := selectableDispatchIDs(state.snap)
	n := len(ids)
	switch k {
	case keyUp:
		if state.selected > 0 {
			state.selected--
		}
	case keyDown:
		if state.selected+1 < n {
			state.selected++
		}
	case keyToggle:
		if n == 0 {
			state.followID = ""
			return false
		}
		id := ids[clampIndex(state.selected, n)]
		if state.followID == id {
			state.followID = ""
		} else {
			state.followID = id
		}
	case keyRefresh:
		return true
	}
	return false
}

func (d *Dashboard) refreshInteractive(
	ctx context.Context, state *interactiveState, fetchFn FetchFunc, detailFn DetailFunc,
) error {
	snap, err := fetchFn(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	oldIDs := selectableDispatchIDs(state.snap)
	selectedID := ""
	if len(oldIDs) > 0 {
		selectedID = oldIDs[clampIndex(state.selected, len(oldIDs))]
	}
	state.snap = snap
	ids := selectableDispatchIDs(snap)
	for i, id := range ids {
		if id == selectedID {
			state.selected = i
		}
	}
	state.selected = clampIndex(state.selected, len(ids))
	return d.drawInteractive(state, detailFn)
}

func (d *Dashboard) drawInteractive(state *interactiveState, detailFn DetailFunc) error {
	d.Width = terminalWidth(d.writer())
	_ = d.screen().Clear()
	_, err := io.WriteString(d.writer(), d.formatInteractive(state, detailFn))
	return err
}

func (d *Dashboard) formatInteractive(state *interactiveState, detailFn DetailFunc) string {
	limit := clampPanelWidth(d.width())
	theme := d.theme()
	snap := state.snap
	selected := ""
	ids := selectableDispatchIDs(snap)
	if len(ids) > 0 {
		selected = ids[clampIndex(state.selected, len(ids))]
	}
	panels := []Panel{d.dispatchPanel(snap, selected, true)}
	if state.followID != "" && detailFn != nil {
		panels = append(panels, outputFollowPanel(state.followID, detailFn(state.followID)))
	}
	if len(snap.Sessions) > 0 {
		panels = append(panels, SessionsPanel(snap.Sessions))
	}
	panels = append(panels, LanesPanel(snap.Lanes), HealthPanel(snap.Health), UsagePanel(snap.Usage))
	var b strings.Builder
	writeDashboardHeader(&b, d.resolveTitle(snap), snap.UpdatedAt, limit, theme)
	for i, p := range panels {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Render(limit, theme))
	}
	footer := "↑/↓ or j/k move  Enter/o follow output  r refresh  q/Esc quit"
	b.WriteByte('\n')
	b.WriteString(theme.Dim(textx.Truncate(footer, limit)))
	b.WriteByte('\n')
	return b.String()
}

func selectableDispatchIDs(snap Snapshot) []string {
	var ids []string
	if snap.DispatchTree != nil {
		for _, line := range tree.Lines(*snap.DispatchTree, tree.View{Now: snap.UpdatedAt}) {
			if line.ID != "" {
				ids = append(ids, string(line.ID))
			}
		}
		return ids
	}
	for _, row := range snap.Dispatches {
		if row.ID != "" {
			ids = append(ids, row.ID)
		}
	}
	return ids
}

func outputFollowPanel(id, body string) Panel {
	var rows []string
	for line := range strings.SplitSeq(strings.TrimSpace(body), "\n") {
		if line != "" {
			rows = append(rows, line)
		}
	}
	if len(rows) == 0 {
		rows = []string{"(no output streamed yet)"}
	}
	return Panel{Title: fmt.Sprintf("Output: %s", id), Rows: rows, Status: "follow"}
}

func clampIndex(idx, n int) int {
	if n <= 0 || idx < 0 {
		return 0
	}
	if idx >= n {
		return n - 1
	}
	return idx
}

const escDisambiguateTimeout = 50 * time.Millisecond

func readNavKeys(in io.Reader, out chan<- navKey) {
	defer close(out)
	raw := make(chan byte, 64)
	go readRawBytes(in, raw)
	for b := range raw {
		k := consumeNavKey(b, raw, escDisambiguateTimeout)
		if k == keyNone {
			continue
		}
		out <- k
		if k == keyQuit {
			return
		}
	}
}

func readRawBytes(in io.Reader, out chan<- byte) {
	defer close(out)
	buf := make([]byte, 32)
	for {
		n, err := in.Read(buf)
		for i := range n {
			out <- buf[i]
		}
		if err != nil || n == 0 {
			return
		}
	}
}

func consumeNavKey(first byte, rest <-chan byte, escWait time.Duration) navKey {
	if first == 0x1b {
		return consumeEscapeSeq(rest, escWait)
	}
	switch first {
	case 'q', 'Q', 0x03:
		return keyQuit
	case 'k', 'K':
		return keyUp
	case 'j', 'J':
		return keyDown
	case '\r', '\n', 'o', 'O':
		return keyToggle
	case 'r', 'R':
		return keyRefresh
	}
	return keyNone
}

func consumeEscapeSeq(rest <-chan byte, escWait time.Duration) navKey {
	second, ok := nextByte(rest, escWait)
	if !ok {
		return keyQuit
	}
	switch second {
	case '[':
		return consumeCSI(rest, escWait)
	case 'O':
		third, ok := nextByte(rest, escWait)
		if !ok {
			return keyNone
		}
		return arrowKey(third)
	case ']':
		drainOSC(rest, escWait)
		return keyNone
	default:
		return keyNone
	}
}

func consumeCSI(rest <-chan byte, escWait time.Duration) navKey {
	var seq []byte
	for range 32 {
		b, ok := nextByte(rest, escWait)
		if !ok {
			return keyNone
		}
		seq = append(seq, b)
		if b >= 0x40 && b <= 0x7e {
			if len(seq) == 1 {
				return arrowKey(b)
			}
			return keyNone
		}
	}
	return keyNone
}

func drainOSC(rest <-chan byte, escWait time.Duration) {
	var prev byte
	for range 256 {
		b, ok := nextByte(rest, escWait)
		if !ok || b == 0x07 || (prev == 0x1b && b == '\\') {
			return
		}
		prev = b
	}
}

func arrowKey(b byte) navKey {
	switch b {
	case 'A':
		return keyUp
	case 'B':
		return keyDown
	}
	return keyNone
}

func nextByte(ch <-chan byte, timeout time.Duration) (byte, bool) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case b, ok := <-ch:
		return b, ok
	case <-t.C:
		return 0, false
	}
}
