// record_index.go: RecordIndex, the per-build dispatch-dir listing with a cached launcher per record file.

package agent

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// RecordIndex loads many records while listing the dispatch dir at most once; the zero value is ready.
type RecordIndex struct {
	names  []string
	listed bool
	// Launchers maps a record file name to its launcher id ("" none), filled by LaunchedNames; a caller may persist it.
	Launchers map[string]string
	// LaunchersGrew reports that Launchers changed since the caller loaded it.
	LaunchersGrew bool
}

func (x *RecordIndex) list(dir string) ([]string, error) {
	if x.listed {
		return x.names, nil
	}
	names, err := recordNames(dir)
	if err == nil {
		x.names, x.listed = names, true
	}
	return names, err
}

// Load resolves each id like LoadRecord and skips the ones that do not resolve.
func (x *RecordIndex) Load(ids []string) []Record {
	var out []Record
	for _, id := range ids {
		if r, err := loadRecord(id, x.list); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// Launched is one record file and the session that launched it.
type Launched struct{ Name, Launcher string }

// LaunchedNames lists, oldest first, record files at or after since launched by sessions; launchers are cached.
func (x *RecordIndex) LaunchedNames(sessions map[string]bool, since time.Time) []Launched {
	dir := paths.DispatchDir()
	names, _ := x.list(dir)
	from := ""
	if !since.IsZero() {
		from = since.UTC().Format("20060102T150405")
	}
	marker := []byte(`"launcher"`)
	if x.Launchers == nil {
		x.Launchers = map[string]string{}
	}
	var out []Launched
	for _, n := range names {
		if n < from {
			continue
		}
		launcher, known := x.Launchers[n]
		if !known {
			b, err := os.ReadFile(filepath.Join(dir, n))
			if err != nil {
				continue
			}
			if bytes.Contains(b, marker) {
				var head struct {
					Launcher string `json:"launcher"`
				}
				if json.Unmarshal(b, &head) != nil {
					continue // undecodable now (maybe mid-write): retry on the next listing
				}
				launcher = head.Launcher
			}
			x.Launchers[n], x.LaunchersGrew = launcher, true
		}
		if sessions[launcher] {
			out = append(out, Launched{n, launcher})
		}
	}
	x.pruneLaunchers(names)
	return out
}

// ReadNamed decodes the record file name from the dispatch dir.
func ReadNamed(name string) (Record, error) {
	return readRecord(filepath.Join(paths.DispatchDir(), name))
}

// pruneLaunchers drops cached launchers of records no longer listed.
func (x *RecordIndex) pruneLaunchers(names []string) {
	if len(x.Launchers) == 0 {
		return
	}
	live := make(map[string]bool, len(names))
	for _, n := range names {
		live[n] = true
	}
	for n := range x.Launchers {
		if !live[n] {
			delete(x.Launchers, n)
			x.LaunchersGrew = true
		}
	}
}
