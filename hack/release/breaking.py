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
    release-please-config.json in their tree) were made under the rule
    before it: a "BREAKING CHANGE:" footer anywhere in their history covers
    them, and publish.py carries those footers into the notes, because
    release-please cannot read a footer under a subject that is not
    conventional. With no such footer they are refused together.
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
    if legacy and not legacy_footers(previous, tag):
        missing.append(("changes merged before the pull request record, with no BREAKING CHANGE footer in"
                        " their history,", sorted(set(legacy))))
    return missing


def last_before_convention(previous, tag):
    """The last commit on main's first-parent line in previous..tag from before the convention, or None."""
    last = None
    for commit in git("rev-list", "--first-parent", "--reverse", previous + ".." + tag).split():
        if under_convention(commit):
            break
        last = commit
    return last


def legacy_footers(previous, tag):
    """(subject, footer) for each commit before the convention in previous..tag with a BREAKING CHANGE footer.

    Every commit in that history counts, branch commits included, as under
    the rule those merges were made with. Oldest first.
    """
    last = last_before_convention(previous, tag)
    if last is None:
        return []
    found = []
    for entry in git("log", "--reverse", "--format=%s%x00%B%x1e", previous + ".." + last).split("\x1e"):
        subject, _, message = entry.strip().partition("\x00")
        footer = records.breaking_footer(message)
        if subject and footer:
            found.append((subject, footer))
    return found


LEGACY_HEADING = "## Breaking changes merged before this changelog"


def legacy_section(tag):
    """The notes section that carries the footers from before the convention, or "" when there are none."""
    previous = latest_release(tag + "^")
    footers = [] if previous is None else legacy_footers(previous, tag)
    if not footers:
        return ""

    def item(subject, footer):
        return "- " + subject + "\n\n" + "\n".join("  " + line if line else "" for line in footer.splitlines())
    return (LEGACY_HEADING + "\n\nThese changes were merged before pull requests recorded their breaking "
            "changes, so the changelog above does not list them. Each says what operators must do.\n\n" +
            "\n\n".join(item(subject, footer) for subject, footer in footers))


def require_records(tag, notes):
    """Refuse a release that changes the API or install without saying whether it breaks.

    The record is a "BREAKING CHANGE:" footer, which release-please puts in
    the notes, or a "Breaking-Change: none" line. A merge without one is
    accepted only when the draft notes carry either line, which the owner
    adds after checking. Merges from before the convention are covered by a
    footer in their history (see unrecorded_merges). The first release has
    nothing to compare against.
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
