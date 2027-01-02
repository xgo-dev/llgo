#!/usr/bin/env python3

"""Configure the runner's Ubuntu mirror lists and bounded APT downloads.

Mirrors upstream/main .github/actions/setup-deps/ubuntu_apt.py to avoid stalled
Ubuntu mirrors and broken IPv6 routes on GitHub Actions Linux runners.
"""

import pathlib
import sys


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
    # from packages.microsoft.com, so disable those unrelated third-party lists
    # while keeping strict error checking for Ubuntu and apt.llvm.org sources.
    sources_dir = apt_dir / "sources.list.d"
    if sources_dir.is_dir():
        for entry in sorted(sources_dir.iterdir()):
            if entry.suffix not in (".list", ".sources") or not entry.is_file():
                continue
            try:
                content = entry.read_text(encoding="utf-8", errors="ignore")
            except OSError:
                continue
            if "packages.microsoft.com" in content:
                entry.rename(entry.with_suffix(entry.suffix + ".disabled"))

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
