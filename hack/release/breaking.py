"""The release-time breaking-change guard.

publish.py runs it on every attempt before it publishes a draft, and
release_pr.py runs it on each push to main to report on the open release
pull request. See records.py for the record itself and ADR 0095.
"""

import subprocess

import records


def latest_release(revision):
    """The nearest v* tag reachable from revision, or None when there is none.

    "No earlier tag" is told apart from a failure: a shallow checkout, an
    unknown tag or any other git error raises, so the guard fails closed
    rather than treating the release as the first.
    """
    shallow = subprocess.run(["git", "rev-parse", "--is-shallow-repository"], capture_output=True, text=True)
    if shallow.returncode != 0 or shallow.stdout.strip() != "false":
        raise ValueError("cannot find the previous release in a shallow or unreadable checkout;"
                         " fetch the full history (fetch-depth: 0)")
    previous = subprocess.run(["git", "describe", "--tags", "--abbrev=0", "--match", "v*", revision],
                              capture_output=True, text=True)
    if previous.returncode == 0:
        return previous.stdout.strip()
    # describe failed: it is the first release only if git can list the tags
    # merged into revision and none of them is a v* tag.
    merged = subprocess.run(["git", "tag", "--list", "v*", "--merged", revision], capture_output=True, text=True)
    if merged.returncode == 0 and not merged.stdout.strip():
        return None
    raise ValueError("cannot find the release before " + revision + ": " +
                     (previous.stderr.strip() or merged.stderr.strip() or "git describe failed"))


def git(*args):
    return subprocess.check_output(["git", *args], text=True)


# The file whose arrival on main started the pull request record. A merge
# before it predates the convention; see require_records.
CONVENTION_MARKER = "release-please-config.json"


def under_convention(commit):
    return subprocess.run(["git", "cat-file", "-e", commit + ":" + CONVENTION_MARKER],
                          capture_output=True).returncode == 0


def unrecorded_merges(previous, tag):
    """The changes in previous..tag that need a breaking-change record and have none.

    Each commit on main's first-parent line that changed api/, config/ or
    examples/ needs a record in its own message: for a merged pull request,
    its description. Commits from before the convention (no
    release-please-config.json in their tree) keep the rule they were made
    under: one record anywhere in the release covers them.
    """
    missing, legacy = [], []
    for commit in git("rev-list", "--first-parent", "--reverse", previous + ".." + tag).split():
        touched = records.compatibility_paths(git("diff", "--name-only", commit + "^1", commit).split())
        if not touched:
            continue
        if not under_convention(commit):
            legacy += touched
            continue
        message = git("log", "-1", "--format=%B", commit)
        if not records.has_record(message):
            missing.append((commit[:12] + " " + message.splitlines()[0], touched))
    if legacy and not records.has_record(git("log", "--format=%B", previous + ".." + tag)):
        missing.append(("changes merged before the pull request record", sorted(set(legacy))))
    return missing


def require_records(tag, notes):
    """Refuse a release that changes the API or install without saying whether it breaks.

    The record is a "BREAKING CHANGE:" footer, which release-please puts in
    the notes, or a "Breaking-Change: none" line. A merge without one is
    accepted only when the draft notes carry either line, which the owner
    adds after checking. The first release has nothing to compare against.
    """
    previous = latest_release(tag + "^")
    if previous is None or records.has_record(notes):
        return
    missing = unrecorded_merges(previous, tag)
    if not missing:
        return
    listed = "; ".join(change + " changed " + records.describe(paths) for change, paths in missing)
    raise ValueError("this release changes the API or install without a breaking-change record: " + listed +
                     ". Edit the draft release's notes: describe what operators must do on a line starting '" +
                     records.FOOTER_LINE.split("<")[0].strip() + "', or add the line '" + records.NONE_LINE +
                     "' if nothing breaks; then run Releases with tag " + tag + " again")
