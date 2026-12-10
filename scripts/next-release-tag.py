#!/usr/bin/env python3
import re
import subprocess


VERSION_TAG = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
HEADER = re.compile(r"^([a-z]+)(?:\([^\n()]+\))?(!)?: ", re.IGNORECASE)
BREAKING_FOOTER = re.compile(r"^BREAKING[ -]CHANGE: \S", re.MULTILINE)


def git(*args):
    return subprocess.check_output(["git", *args], text=True)


def next_tag():
    versions = []
    for tag in git("tag", "--merged", "HEAD").splitlines():
        match = VERSION_TAG.fullmatch(tag)
        if match:
            versions.append((tuple(map(int, match.groups())), tag))

    (major, minor, patch), previous = max(versions, default=((0, 0, 0), None))
    revision_range = f"{previous}..HEAD" if previous else "HEAD"
    bump = 0
    for message in git("log", "-z", "--format=%B", revision_range).split("\0"):
        subject, _, body = message.partition("\n")
        header = HEADER.match(subject)
        if BREAKING_FOOTER.search(body) or (header and header[2]):
            bump = 3
            break
        if header and header[1].lower() == "feat":
            bump = max(bump, 2)
        if header and header[1].lower() in {"fix", "perf", "revert"}:
            bump = max(bump, 1)

    if bump == 3:
        return f"v{major + 1}.0.0"
    if bump == 2:
        return f"v{major}.{minor + 1}.0"
    if bump == 1:
        return f"v{major}.{minor}.{patch + 1}"
    raise SystemExit(f"No release-worthy commits since {previous or 'the beginning of main'}.")


if __name__ == "__main__":
    print(next_tag())
