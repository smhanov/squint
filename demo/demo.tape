# Demo recording for the README (spec §14.7, §15): one vhs tape that
# walks the core workflow — the uncommitted changes entry, a commit, a
# file, a hunk, and the viewer modes.
#
# Regenerate the GIF with:
#
#   vhs demo/demo.tape
#
# The recording needs the vhs binary plus ffmpeg, and a scratch repo
# named squint-demo-repo in the checkout root with a ./squint binary and
# a dirty worktree: one staged change, one unstaged change in a different
# file, and one untracked file, so the synthetic row lists all three.
Output demo/demo.gif
Set FontSize 16
Set Width 1400
Set Height 800
Set Theme "Dracula"

Type "cd squint-demo-repo"
Enter
Sleep 300ms
Type "./squint"
Enter
Sleep 2500ms
Enter
Sleep 900ms
Type "]"
Sleep 900ms
Type "]"
Sleep 900ms
Type "1"
Sleep 250ms
Down
Sleep 700ms
Type "d"
Sleep 1600ms
Type "d"
Sleep 900ms
Tab
Sleep 450ms
Down
Sleep 700ms
Enter
Sleep 1100ms
Type "s"
Sleep 1200ms
Type "i"
Sleep 1300ms
Type "q"
Sleep 600ms
