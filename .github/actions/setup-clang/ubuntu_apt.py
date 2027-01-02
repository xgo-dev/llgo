#!/usr/bin/env python3

"""Configure the runner's Ubuntu mirror lists and bounded APT downloads.

Mirrors upstream/main .github/actions/setup-deps/ubuntu_apt.py to avoid stalled
Ubuntu mirrors and broken IPv6 routes on GitHub Actions Linux runners.
"""

import pathlib
import re
import sys


MICROSOFT_APT_HOST = "packages.microsoft.com"


def _filter_list_file(entry, content):
    kept = []
    has_active = False
    removed = False
    for line in content.splitlines(keepends=True):
        code = line.split("#", 1)[0]
        if MICROSOFT_APT_HOST in code:
            removed = True
            continue
        kept.append(line)
        if code.strip():
            has_active = True
    if not removed:
        return
    if has_active:
        entry.write_text("".join(kept), encoding="utf-8")
    else:
        entry.rename(entry.with_suffix(entry.suffix + ".disabled"))


def _filter_sources_file(entry, content):
    stanzas = re.split(r"\r?\n[ \t]*\r?\n", content.strip())
    kept = []
    changed = False
    for stanza in stanzas:
        if not stanza.strip():
            continue
        if MICROSOFT_APT_HOST not in stanza:
            kept.append(stanza)
            continue
        # Strip only Microsoft URIs if a single DEB822 stanza mixes hosts
        # (including RFC822 folded continuation lines under URIs:).
        new_lines = []
        uris_kept = 0
        saw_uris = False
        in_uris = False
        stanza_changed = False
        for line in stanza.splitlines():
            if line.lstrip().startswith("#"):
                new_lines.append(line)
                continue
            if re.match(r"^[ \t]*URIs\s*:", line, re.IGNORECASE):
                saw_uris = True
                in_uris = True
                prefix, rest = line.split(":", 1)
                raw_tokens = rest.split()
                tokens = [t for t in raw_tokens if MICROSOFT_APT_HOST not in t]
                if len(tokens) != len(raw_tokens):
                    stanza_changed = True
                uris_kept += len(tokens)
                new_lines.append(f"{prefix}: {' '.join(tokens)}" if tokens else f"{prefix}:")
            elif in_uris and line[:1] in (" ", "\t"):
                raw_tokens = line.split()
                tokens = [t for t in raw_tokens if MICROSOFT_APT_HOST not in t]
                if len(tokens) != len(raw_tokens):
                    stanza_changed = True
                uris_kept += len(tokens)
                if tokens:
                    indent = line[:len(line) - len(line.lstrip(" \t"))]
                    new_lines.append(f"{indent}{' '.join(tokens)}")
            else:
                in_uris = False
                new_lines.append(line)
        if not stanza_changed:
            kept.append(stanza)
            continue
        changed = True
        if saw_uris and uris_kept > 0:
            kept.append("\n".join(new_lines))
    if not changed:
        return
    if kept:
        entry.write_text("\n\n".join(kept) + "\n", encoding="utf-8")
    else:
        entry.rename(entry.with_suffix(entry.suffix + ".disabled"))


def configure(apt_dir, architecture):
    if architecture in ("amd64", "i386"):
        azure = "https://azure.archive.ubuntu.com/ubuntu/"
        archive = (azure, "https://archive.ubuntu.com/ubuntu/")
        security = (azure, "https://security.ubuntu.com/ubuntu/")
    else:
        archive = security = ("https://ports.ubuntu.com/ubuntu-ports/",)

    for name, mirrors in (("apt-mirrors.txt", archive),
                          ("apt-mirrors-security.txt", security)):
        path = apt_dir / name
        if path.exists():
            path.write_text("".join(
                f"{url}\tpriority:{priority}\n"
                for priority, url in enumerate(mirrors, 1)))

    # GitHub-hosted ubuntu-24.04-arm runners pre-install Microsoft's APT repo,
    # which intermittently returns HTTP 429 during `apt-get update` and aborts
    # under `APT::Update::Error-Mode "any"`. LLGo CI never installs packages
    # from packages.microsoft.com, so strip only Microsoft entries while
    # preserving any non-Microsoft repositories in mixed source files.
    sources_dir = apt_dir / "sources.list.d"
    if sources_dir.is_dir():
        for entry in sorted(sources_dir.iterdir()):
            if entry.suffix not in (".list", ".sources") or not entry.is_file():
                continue
            try:
                content = entry.read_text(encoding="utf-8", errors="ignore")
            except OSError:
                continue
            if MICROSOFT_APT_HOST not in content:
                continue
            if entry.suffix == ".list":
                _filter_list_file(entry, content)
            else:
                _filter_sources_file(entry, content)

    conf_dir = apt_dir / "apt.conf.d"
    conf_dir.mkdir(parents=True, exist_ok=True)
    (conf_dir / "80-llgo-downloads").write_text('''\
Acquire::ForceIPv4 "true";
Acquire::Retries "3";
Acquire::http::Timeout "30";
Acquire::https::Timeout "30";
APT::Update::Error-Mode "any";
''')


if __name__ == "__main__":
    configure(pathlib.Path(sys.argv[1]), sys.argv[2])
