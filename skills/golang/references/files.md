# Go File Moves, Atomic Writes and Untrusted Paths

Two rules cover most file code, and they hold for the standard library alone.

## Two rules

1. **A destination is a trusted root plus sanitized parts.** The root comes from configuration, never from the
   request. Untrusted input (user data, scraped titles, uploaded names, URL segments, regex captures) never chooses a
   path level or a separator, and the extension of an untrusted name is untrusted too.
2. **Never assume the file landed where you asked.** When conflict handling picks the real name, act on the path the
   operation returns, not the one you requested.

## Containment: `os.Root` or lexical cleaning

- **Escape from a trusted directory** (`..`, absolute path, symlink): `os.OpenRoot(dir)` (1.24+; `(*os.Root).Rename`
  needs 1.25+) resolves later opens and creates from a directory handle. Limit: it does not clean names, so it will
  create `CON` or `a:b` inside its root.
- **Names invalid on some OS, a floor below 1.24, or a string handed to another API:** clean each part lexically, then
  join under the root. Limit: this matches bytes, not inodes, so a symlink inside the root can still point outside.

With untrusted names and a 1.24+ floor, do both: clean the parts, then open under a `*os.Root`. This module's
floor is in `go.mod`; read it before choosing.

Lexical cleaning of one part: split on `/` and `\`, strip control characters and `\ / : * ? " < > |` from each
segment, then repeat the fixes below until none applies, because each can undo another (a cut can expose a trailing
dot or a bare `CON`):

- strip trailing dots and spaces;
- rename a reserved device stem (the text before the first dot, any letter case: `CON`, `PRN`, `AUX`, `NUL`, and `COM`
  or `LPT` followed by a digit 1-9) even when an extension follows (`con.txt` becomes `con_.txt`);
- cut the segment to 255 bytes on a rune boundary.

Then drop empty, `.` and `..` segments (stripping can create them: a segment of `.`, NUL, `.` becomes `..`) and check
that the joined path still sits under the root before handing it to another API. `path.Clean` and `filepath.Clean`
over a whole path make it well formed, not safe: a leading `..` and an absolute path survive, so use them only on
paths you control.

## Atomic replacement: `fsx.WriteAtomic`

`WriteAtomic` in `internal/platform/fsx/atomic.go` is the harness's whole-file writer. It creates the parent
directory, stages a temp file in the destination directory, writes and syncs it, closes it, sets the permissions,
then renames it over the target. Staging beside the target keeps the rename on one filesystem; on failure it removes
the staged file and joins any removal error into the result.

- Use it for a complete replacement; do not substitute a truncating `os.WriteFile`, which leaves readers a half-written
  file after a crash.
- It syncs the file, not the parent directory. Do not describe it as a power-loss guarantee.
- `statefile.WriteJSON` encodes through the format registry and then calls it.
- Appending is a different contract: `fsx.AppendLine` copies the line, adds a newline if missing, and holds an
  advisory lock for the whole write. Do not use `WriteAtomic` for an append log or `AppendLine` for a replacement.

## Moves and conflicts

- `os.Rename` across volumes fails with `EXDEV` ("invalid cross-device link"): try the rename, and on `EXDEV` copy
  and then delete the source.
- Copy through a synced temp file in the destination directory and rename it in, so a failure leaves no partial
  destination.
- A move onto its own directory entry must delete nothing: unlinking the source would remove the only copy. Neither
  path strings nor `os.SameFile` settle whether two names are one entry. `photo.jpg` and `PHOTO.jpg` are one entry on
  a case-insensitive filesystem and two on a case-sensitive one, and two hard links to one file match `os.SameFile`
  while remaining separate entries. Decide from the target filesystem's behavior before deleting a source.
- For distinct entries: identical content needs no write (a move removes the source); different content takes an
  incrementing suffix (`photo-1.jpg`) with a bounded number of candidates. Never overwrite silently.
- A check for existence before writing races with other writers; the no-replace primitive decides. Link-without-replace
  needs hard links, so on FAT or some network mounts no-overwrite is best effort.

## Symlinks

| Case | Same-filesystem rename | Cross-filesystem move or copy |
| --- | --- | --- |
| Source is a symlink | The link itself moves | The target is copied into a regular file, then the link is removed |
| Destination names a symlink | Existence and equality checks follow it | Same |

A replace operation swaps the link itself and does not follow it; reject a symlink source there.

## Destructive moves

A move deletes its source and has no dry run.

- Do not retry blindly. Inspect source and destination first: a second attempt may pick a new suffix.
- Compare content or file identity before deleting a source; an existence check follows symlinks and proves less.
- A returned error does not mean nothing happened: an interrupted copy can leave an orphaned temp file beside the
  destination with the source already synced.

## Disk full and quota

A copy or cross-filesystem move stages content in the destination directory. Under `ENOSPC` or quota the temp file is
removed and the source is untouched. A same-filesystem rename allocates no file content but still needs a directory
entry.

## Windows long paths

Each segment caps at 255 bytes and a legacy path at 260 characters; longer paths need the `\\?\` prefix, which the
caller adds.

## Extensions

`filepath.Ext` parses extensions. `strings.CutLast` (Go 1.27) slices around a separator and does not.
