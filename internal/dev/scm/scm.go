// Package scm is the one interface over pull-request, CI and comment operations on GitHub and Bitbucket Data Center.
package scm

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// Host kinds.
const (
	GitHub    = "github"
	bitbucket = "bitbucket"
)

// PR is one pull request in the row shape shared by every host.
type PR struct {
	Host    string `json:"host"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	State   string `json:"state"` // open|merged|declined|closed
	Author  string `json:"author"`
	Source  string `json:"source"`
	Target  string `json:"target"`
	URL     string `json:"url"`
	HeadSHA string `json:"headSha,omitempty"`
}

// Check is one CI result.
type Check struct {
	Name  string `json:"name"`
	State string `json:"state"` // pass|fail|pending
	URL   string `json:"url,omitempty"`
}

// ListOpts filters Host.List; State is open|merged|all and Author may be "@me".
type ListOpts struct {
	State, Author string
	Limit         int
}

// CreateOpts is the input of Host.Create; an empty Base means the repo's default branch.
type CreateOpts struct {
	Title, Body, Base string
	Draft             bool
}

// Host is one source host bound to a repository.
type Host interface {
	List(ctx context.Context, o ListOpts) ([]PR, error)
	View(ctx context.Context, id string) (PR, error)
	Diff(ctx context.Context, id string) (string, error)
	Create(ctx context.Context, o CreateOpts) (PR, error)
	// Checks reads a PR's CI results, or a commit's when id is empty and sha is set.
	Checks(ctx context.Context, id, sha string) ([]Check, error)
	Comment(ctx context.Context, id, body, replyTo string) error
}

// Repo names the repository a remote points at: Owner is the GitHub owner or Bitbucket project key.
type Repo struct {
	Kind, Host, Owner, Name string
}

// Detect classifies a git remote URL; any non-GitHub remote is Bitbucket.
func Detect(remote string) (Repo, error) {
	host, path, ok := splitRemote(strings.TrimSpace(remote))
	if !ok {
		return Repo{}, fmt.Errorf("cannot parse git remote %q", redact(remote))
	}
	lower := strings.ToLower(host)
	isHTTP := strings.HasPrefix(strings.TrimSpace(remote), "http")
	isSCP := !strings.Contains(remote, "://")
	parts := strings.FieldsFunc(strings.TrimSuffix(strings.TrimRight(path, "/"), ".git"), func(r rune) bool { return r == '/' })
	if lower == "github.com" || strings.HasSuffix(lower, ".github.com") {
		if len(parts) != 2 {
			return Repo{}, fmt.Errorf("remote %q is not owner/repo", redact(remote))
		}
		return Repo{GitHub, host, parts[0], parts[1]}, nil
	}
	return bitbucketRepo(host, parts, isHTTP, isSCP, remote)
}

// bitbucketRepo reads {project}/{repo} behind /scm/ (https) or a leading ssh port segment of an scp-like remote.
func bitbucketRepo(host string, parts []string, isHTTP, isSCP bool, remote string) (Repo, error) {
	hasScm := false
	for i, p := range parts { // a context path (/bitbucket, /stash) may precede scm
		if strings.EqualFold(p, "scm") {
			parts, hasScm = parts[i+1:], true
			break
		}
	}
	if !hasScm && isSCP && len(parts) > 0 && textutil.IsDigits(parts[0]) {
		parts = parts[1:]
	}
	if len(parts) != 2 || (isHTTP && !hasScm) {
		return Repo{}, fmt.Errorf("remote %q is not a Bitbucket {project}/{repo} path", redact(remote))
	}
	return Repo{bitbucket, host, strings.ToUpper(parts[0]), parts[1]}, nil
}

// redact drops userinfo from a URL remote so credentials never reach an error message.
func redact(remote string) string {
	scheme, rest, ok := strings.Cut(remote, "://")
	if !ok {
		return remote
	}
	if u, err := url.Parse(remote); err == nil {
		u.User = nil
		return u.String()
	}
	// unparsable (a "/" in the password): cut through the last "@" so no tail of the secret survives
	if _, host, ok := strings.CutLast(rest, "@"); ok {
		return scheme + "://***@" + host
	}
	return remote
}

func splitRemote(r string) (host, path string, ok bool) {
	if h, p, ok := plainHTTPSRemote(r); ok {
		return h, p, true
	}
	if strings.Contains(r, "://") {
		u, err := url.Parse(r)
		if err != nil || u.Hostname() == "" {
			return "", "", false
		}
		return u.Hostname(), u.Path, true
	}
	at := strings.LastIndex(r, "@")
	h, p, found := strings.Cut(r[at+1:], ":")
	return h, p, found && h != "" && p != ""
}

// plainHTTPSRemote handles only URLs whose host and path need no URL decoding or validation.
func plainHTTPSRemote(r string) (host, path string, ok bool) {
	if !strings.HasPrefix(r, "https://") {
		return "", "", false
	}
	h, p, found := strings.Cut(r[len("https://"):], "/")
	if !found || h == "" || !plainURLPart(h, false) || !plainURLPart(p, true) {
		return "", "", false
	}
	return h, "/" + p, true
}

func plainURLPart(s string, path bool) bool {
	punct := ".-"
	if path {
		punct = ".-/_"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(punct, c) >= 0 {
			continue
		}
		return false
	}
	return true
}

// OriginURL reads the current directory's origin remote.
func OriginURL(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "remote", "get-url", "origin").Output()
	if err != nil {
		if ee, ok := errors.AsType[*exec.ExitError](err); ok { // Output captures git's stderr on the ExitError
			if msg := strings.TrimSpace(string(ee.Stderr)); msg != "" {
				return "", fmt.Errorf("git remote get-url origin: %w: %s", err, msg)
			}
		}
		return "", fmt.Errorf("git remote get-url origin: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// checkDigits rejects a PR or comment id that is not all digits, matching the GitHub host.
func checkDigits(what, v string) error {
	if !textutil.IsDigits(v) {
		return fmt.Errorf("invalid %s %q: want digits", what, v)
	}
	return nil
}

// Open resolves the current directory's origin remote to a Host.
func Open(ctx context.Context) (Host, error) {
	remote, err := OriginURL(ctx)
	if err != nil {
		return nil, err
	}
	repo, err := Detect(remote)
	if err != nil {
		return nil, err
	}
	if repo.Kind == GitHub {
		return NewGitHub(repo.Owner, repo.Name), nil
	}
	token, _, err := vault.Lookup("BITBUCKET_TOKEN")
	if err != nil {
		return nil, fmt.Errorf("BITBUCKET_TOKEN: %w", err)
	}
	if token == "" {
		return nil, errors.New("BITBUCKET_TOKEN is not set; run `claude-code vault set secrets BITBUCKET_TOKEN`")
	}
	base := bitbucketURL()
	if base == "" { // the ssh port is not the HTTP port; an http(s) remote keeps its own host:port
		base = "https://" + repo.Host
		if u, err := url.Parse(remote); err == nil && strings.HasPrefix(u.Scheme, "http") {
			if u.Scheme != "https" {
				return nil, errors.New("origin is plain http; the Bitbucket token would travel in clear: set BITBUCKET_URL to opt in")
			}
			base = u.Scheme + "://" + u.Host + contextPath(u.Path)
		}
	}
	return NewBitbucket(base, repo.Owner, repo.Name, token), nil
}

// contextPath is the path before the /scm/ segment of an https remote ("/bitbucket"), or "" when there is none.
func contextPath(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for i, p := range segs {
		if strings.EqualFold(p, "scm") {
			if i == 0 {
				return ""
			}
			return "/" + strings.Join(segs[:i], "/")
		}
	}
	return ""
}

// bitbucketURL is the Data Center server root from vault env, then the process env.
func bitbucketURL() string {
	if v := strings.TrimSpace(providers.CustomEnv()["BITBUCKET_URL"]); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("BITBUCKET_URL"))
}
