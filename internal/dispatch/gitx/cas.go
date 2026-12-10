package gitx

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Ref prefixes include the typed commit queue and the separate JSON queue namespace.
const (
	LanesPrefix  = "refs/lanes/"
	QueuePrefix  = "refs/land-queue/"
	ReviewPrefix = "refs/lanes-review/"
	ZeroSHA      = "0000000000000000000000000000000000000000"
)

// ErrConflict means another writer changed the expected value; callers decide whether to try again.
var ErrConflict = errors.New("git ref compare-and-swap conflict")

// ErrStale is the same CAS mismatch for callers using the typed queue helpers.
var ErrStale = ErrConflict

// LandedRef is the terminal landed-receipt ref of lane.
func LandedRef(lane ids.LaneName) string { return LanesPrefix + string(lane) + "/landed" }

// EjectedRef is the terminal ejected-receipt ref of lane.
func EjectedRef(lane ids.LaneName) string { return LanesPrefix + string(lane) + "/ejected" }

// ParentRef records the lanes that lane is stacked on.
func ParentRef(lane ids.LaneName) string { return LanesPrefix + string(lane) + "/parent" }

// ReviewRef is the content-addressed review verdict ref of a patch-id.
func ReviewRef(patchID string) string { return ReviewPrefix + patchID }

// ZeroOID returns the create-if-absent value for the repository's storage hash format.
func ZeroOID(ctx context.Context, repo string) (string, error) {
	result, err := command(ctx, repo, true, "", "rev-parse", "--show-object-format")
	if err != nil {
		return "", err
	}
	switch strings.TrimSpace(string(result.Stdout)) {
	case "sha1":
		return ZeroSHA, nil
	case "sha256":
		return strings.Repeat("0", 64), nil
	default:
		return "", fmt.Errorf("unsupported git object format %q", result.Stdout)
	}
}

// CAS compares explicit oldSHA: zeros create if absent; empty newSHA deletes only if nonzero oldSHA matches.
func CAS(ctx context.Context, repo, ref, newSHA, oldSHA string) error {
	if err := validRef(ref); err != nil {
		return err
	}
	if err := validUpdate(newSHA, oldSHA); err != nil {
		return fmt.Errorf("CAS %q: %w", ref, err)
	}
	line := fmt.Sprintf("update %s %s %s\n", ref, newSHA, oldSHA)
	if newSHA == "" {
		line = fmt.Sprintf("delete %s %s\n", ref, oldSHA)
	}
	_, err := command(ctx, repo, false, "option no-deref\n"+line,
		"-c", "core.filesRefLockTimeout=0", "update-ref", "--stdin")
	if err == nil || ctx.Err() != nil {
		return err
	}
	return classifyCAS(ctx, repo, ref, oldSHA, err)
}

func validUpdate(newSHA, oldSHA string) error {
	if !validOID(oldSHA) {
		return errors.New("expected an explicit full old object ID")
	}
	if newSHA == "" {
		if isZero(oldSHA) {
			return errors.New("deletion requires a nonzero old object ID")
		}
		return nil
	}
	if !validOID(newSHA) || isZero(newSHA) || len(newSHA) != len(oldSHA) {
		return errors.New("expected a nonzero new object ID with the same hash format as the old ID")
	}
	return nil
}

func classifyCAS(ctx context.Context, repo, ref, oldSHA string, cause error) error {
	current, exists, err := ReadRef(ctx, repo, ref)
	if err != nil {
		return errors.Join(cause, err)
	}
	if (exists && current != oldSHA) || (!exists && !isZero(oldSHA)) {
		return fmt.Errorf("%w: %s: %w", ErrConflict, ref, cause)
	}
	return cause
}

// CASUpdate accepts an empty oldSHA as create-if-absent for typed queue and receipt callers.
func CASUpdate(ctx context.Context, repo, ref, newSHA, oldSHA string) error {
	if newSHA == "" {
		return fmt.Errorf("update %s: new object ID is required", ref)
	}
	if oldSHA == "" {
		// CAS requires both IDs in one hash format, so the new ID's length names the repository's zero ID.
		oldSHA = strings.Repeat("0", len(newSHA))
	}
	return CAS(ctx, repo, ref, newSHA, oldSHA)
}

// CASDelete removes a ref only while it names the explicit, nonzero oldSHA.
func CASDelete(ctx context.Context, repo, ref, oldSHA string) error {
	return CAS(ctx, repo, ref, "", oldSHA)
}

// ReadRef reports absence separately from repository or I/O errors, without revision-expression expansion.
func ReadRef(ctx context.Context, repo, ref string) (string, bool, error) {
	if err := validRef(ref); err != nil {
		return "", false, err
	}
	values, err := ListRefs(ctx, repo, ref)
	value, ok := values[ref]
	return value, ok, err
}

// ListRefs returns literal prefix matches, not git's glob interpretation of caller input.
func ListRefs(ctx context.Context, repo, prefix string) (map[string]string, error) {
	return ListRefsAny(ctx, repo, prefix)
}

// WriteJSON writes a JSON blob and CAS-points ref at it; payload may be a typed value or raw JSON bytes.
func WriteJSON(ctx context.Context, repo, ref string, payload any, oldSHA string) (string, error) {
	if err := validRef(ref); err != nil {
		return "", err
	}
	if raw, ok := payload.([]byte); ok {
		payload = json.RawMessage(raw)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal %s: %w", ref, err)
	}
	result, err := command(ctx, repo, false, string(data), "hash-object", "-w", "--stdin")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(result.Stdout))
	if err := CASUpdate(ctx, repo, ref, oid, oldSHA); err != nil {
		return "", err
	}
	return oid, nil
}

// ReadJSON decodes the exact blob observed at ref and returns its OID for a subsequent CAS.
func ReadJSON(ctx context.Context, repo, ref string, dst any) (string, bool, error) {
	oid, exists, err := ReadRef(ctx, repo, ref)
	if err != nil || !exists {
		return oid, exists, err
	}
	result, err := command(ctx, repo, true, "", "cat-file", "blob", oid)
	if err != nil {
		return oid, true, err
	}
	if err := json.Unmarshal(result.Stdout, dst); err != nil {
		return oid, true, fmt.Errorf("decode %s: %w", ref, err)
	}
	return oid, true, nil
}

// refForbidden is every byte git check-ref-format rejects anywhere in a ref name, besides ASCII controls.
const refForbidden = " ~^:?*[\\\x7f"

// validRef applies git check-ref-format's rules in process; a subprocess per ref read or write cost about 8 ms.
func validRef(ref string) error {
	bad := !strings.HasPrefix(ref, "refs/") || strings.ContainsAny(ref, refForbidden) ||
		strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.HasSuffix(ref, ".")
	for _, r := range ref {
		bad = bad || r < 0x20
	}
	for part := range strings.SplitSeq(ref, "/") {
		bad = bad || part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock")
	}
	if bad {
		return fmt.Errorf("invalid full ref %q", ref)
	}
	return nil
}

func validOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	_, err := hex.DecodeString(oid)
	return err == nil && strings.ToLower(oid) == oid
}

func isZero(oid string) bool { return strings.Trim(oid, "0") == "" }

func command(ctx context.Context, repo string, readOnly bool, input string, args ...string) (proc.Result, error) {
	argv := []string{"-C", repo}
	if readOnly {
		argv = append(argv, "--no-optional-locks")
	}
	result, err := proc.Run(ctx, proc.Spec{Name: "git", Args: append(argv, args...), Stdin: strings.NewReader(input)})
	if err != nil {
		return result, fmt.Errorf("git %s in %q: %w: %s", args[0], repo, err, strings.TrimSpace(string(result.Stderr)))
	}
	return result, nil
}
