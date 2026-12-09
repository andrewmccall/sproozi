"""The conventional pull request title and the breaking-change record.

Shared by pull_request.py, which checks each pull request, and publish.py,
which checks every merge in a release again before it publishes. See
docs/contributing/releases.md and ADR 0095.

A pull request's title becomes its merge commit's subject and its description
the merge commit's body, which release-please reads for the version and the
release notes.
"""

import re

# Types release-please reads. feat, fix, perf and revert appear in the notes;
# the rest are recorded in history only.
TYPES = ("feat", "fix", "perf", "revert", "docs", "style", "refactor", "test", "build", "ci", "chore")
TITLE = re.compile(r"^(?P<type>[a-z]+)(?:\((?P<scope>[^()\s][^()]*)\))?(?P<bang>!)?: (?P<subject>\S.*)$")

# Paths whose change usually needs operator action on upgrade: the API types,
# every install manifest and the examples operators apply beside them.
COMPATIBILITY_PATHS = ("api/", "config/", "examples/")

# The two accepted records, each on a line of its own.
FOOTER_LINE = "BREAKING CHANGE: <what operators must do>"
NONE_LINE = "Breaking-Change: none"
FOOTER = re.compile(r"(?m)^BREAKING[ -]CHANGE:[ \t]*\S")
NONE = re.compile(r"(?mi)^Breaking-Change:[ \t]*none[ \t]*$")

# release-please splits a merge commit's message at a blank line followed by
# a conventional prefix, so such a paragraph becomes a changelog entry of its own.
SPLIT = re.compile(r"\n\n(?=(?:feat|fix|docs|style|refactor|perf|test|build|ci|chore|revert)(?:\(.*?\))?: )")


def normalise(text):
    return (text or "").replace("\r\n", "\n")


def title_problem(title):
    """Why title is not a conventional pull request title, or None."""
    match = TITLE.match(title or "")
    if match and match.group("type") in TYPES:
        return None
    return (f"the title {title!r} is not a conventional title. Rename the pull request to "
            "'type(scope): summary', where type is one of " + ", ".join(TYPES) +
            ", the (scope) is optional, and a '!' before the colon marks a breaking change, "
            "for example 'fix(gateway): refuse an unsigned request' or 'feat(api)!: rename spec.limits'")


def is_breaking_title(title):
    match = TITLE.match(title or "")
    return bool(match and match.group("bang"))


def has_footer(message):
    return bool(FOOTER.search(normalise(message)))


def records_none(message):
    return bool(NONE.search(normalise(message)))


def breaking_footer(message):
    """The whole text of a "BREAKING CHANGE:" footer, up to the next trailer or the end, or "".

    The footer says what operators must do, so it is published whole; a
    trailer such as "Co-Authored-By:" ends it.
    """
    match = re.search(r"(?ms)^BREAKING[ -]CHANGE:[ \t]*(.*?)(?=^[A-Za-z-]+: |\Z)", normalise(message))
    return match.group(1).strip() if match else ""


def has_record(message):
    return has_footer(message) or records_none(message)


def compatibility_paths(paths):
    return sorted({path for path in paths if path.startswith(COMPATIBILITY_PATHS)})


def stray_entries(title, body):
    """Description paragraphs release-please would read as changelog entries of their own."""
    parts = SPLIT.split(normalise(title) + "\n\n" + normalise(body))
    return [part.splitlines()[0] for part in parts[1:]]


def describe(paths, limit=5):
    return ", ".join(paths[:limit]) + (" and more" if len(paths) > limit else "")
