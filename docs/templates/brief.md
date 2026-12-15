# Brief template

Written by agents dispatch; read by the leaf agent and SubagentStart.

```text
Goal: <one outcome, and why it is wanted>
Role: author
Owns:
- <exact file or directory the leaf may edit; a scout brief says read-only, a reviewer brief lists the files it fixes>
Context:
- <[file:symbol] entry point, decision, recalled note or plan path; name files, never paste them>
Ruled out:
- <approach tried or rejected, or a fact already checked>
Recall:
- note <note name> (<memory/ path of the note>): <why it bears here>
- guidance <guidance section id> (<file holding the section>)
Done check: <command whose output proves the goal, and what correct output looks like>
On block: <what to report on a missing credential, a red check, an unowned file or a missing dependency>

Edit only the paths under Owns. A file you need but do not own is never edited, even when the goal names it: stop before editing it and hand back status NEEDS_CONTEXT with each such path in needs_owns.
```
