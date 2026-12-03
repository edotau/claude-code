# Go File Moves and Untrusted Paths

Source: [spf13/go-skills fileflow-pathologize](https://github.com/spf13/go-skills/blob/main/fileflow-pathologize/SKILL.md).
`spf13/fileflow` and `spf13/pathologize` are one implementation of the two rules below; the rules hold for stdlib
code too. Harness scratch and state paths: [languages.md → Go](../../../docs/reference/languages.md#layout-and-placement).

## Two rules

1. **A destination is a trusted root plus sanitized parts.** The root comes from configuration, never the request.
   Untrusted input (user data, scraped titles, uploaded names, URL segments, regex captures) never chooses a path
   level or a separator. The extension of an untrusted name is untrusted too.
2. **Never assume the file landed where you asked.** Conflict handling picks the real name; act on the path the
   operation returns.

## Containment: `os.Root` or lexical sanitizing

| Threat | Tool | Limit |
| --- | --- | --- |
| Escape from a trusted directory (`..`, absolute path, symlink) | `os.OpenRoot(dir)` (Go 1.24+): later opens and creates resolve from a directory handle (`(*os.Root).Rename` needs Go 1.25+) | Does not sanitize names: it creates `CON` or `a:b` inside its root |
| A name invalid on some OS, a floor below 1.24, or a string handed to another API | Lexical cleaning of each part (`pathologize.Join(root, parts...)`) | Matches bytes, not inodes: a symlink inside the root can still point outside it |

With untrusted names on a 1.24+ floor, do both: sanitize the parts, then open under a `*os.Root`.

Lexical cleaning of one part: split on `/` and `\`, strip control characters and `` \ / : * ? " < > | `` from each
segment, then repeat the fixes below until none applies, because each can undo another (a cut can expose a trailing
dot or a bare `CON`):

- strip trailing dots and spaces;
- rename a reserved device stem (text before the first dot, any letter case: `CON`, `PRN`, `AUX`, `NUL`, and `COM`
  or `LPT` followed by `1`-`9`, `¹`, `²` or `³`), even with an extension (`con.txt` → `con_.txt`);
- cut the segment to 255 bytes on a rune boundary.

Then drop empty, `.` and `..` segments (stripping can create them: `.\x00.` becomes `..`) and check the joined path
stays under the root before passing it to another API.

The root stays verbatim (drive and UNC prefixes kept).
`path.Clean` (slash-only paths) and `filepath.Clean` (OS paths) over a whole path make it valid, not safe: a leading
`..` and an absolute path survive, so use them only on paths you control.

## Moves and conflicts

- `os.Rename` across volumes fails with `EXDEV` ("invalid cross-device link"): rename, and on `EXDEV` copy then
  delete the source.
- Copy through a synced temp file in the destination directory, then rename it in, so a failure leaves no partial
  destination.
- A move onto its own directory entry must delete nothing: unlinking the source would remove the only copy. Neither
  path strings nor `os.SameFile` settle whether two names are one entry. `photo.jpg` and `PHOTO.jpg` are one entry
  on a case-insensitive filesystem and two on a case-sensitive one, and two hard links to one file match
  `os.SameFile` yet are separate entries. Decide from the target filesystem's behavior before deleting a source.
- For distinct entries: identical content needs no write (a move removes the source); different content takes an
  incrementing suffix (`photo-1.jpg`) with a bounded number of candidates. Never overwrite silently.
- A pre-check for existence before writing races; the no-replace primitive decides. Link-without-replace needs hard
  links, so on FAT or some network mounts no-overwrite is best-effort.

## Symlinks

| Case | Same-filesystem rename | Cross-filesystem move or copy |
| --- | --- | --- |
| Source is a symlink | The link itself moves | Dereferenced into a regular file, then the link is removed |
| Destination names a symlink | Existence and equality checks follow it | Same |

A replace operation swaps the link itself and does not follow it; reject a symlink source there.

## Destructive moves

A move deletes its source and has no dry run.

- Never retry blind. Inspect source and destination first: a second attempt may pick a new suffix.
- Compare content or file identity before deleting a source; an existence check follows symlinks and proves less.
- A returned error does not mean nothing happened: an interrupted copy can leave an orphaned temp file beside the
  destination with the source already synced.

## Disk full and quota

A copy or cross-filesystem move stages content in the destination directory: under `ENOSPC` or quota the temp file is
removed and the source is untouched. A same-filesystem rename allocates no file content but still needs a directory
entry.

## Windows long paths

Each segment caps at 255 bytes and a legacy path at 260 characters; longer paths need the `\\?\` prefix, which the
caller adds.

## Testing

Rename, link, `fsync`, `chmod` and device checks are OS primitives a memory filesystem cannot model, so a fake tests
the fake. Run moves against a real `t.TempDir()`; unit-test the pure parts (name sanitizing, suffix selection) without
disk.

## Extensions

`filepath.Ext` parses extensions. `strings.CutLast` (Go 1.27) slices around a separator and does not.
