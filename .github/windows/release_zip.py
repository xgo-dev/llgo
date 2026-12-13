"""Create WinGet-compatible ZIPs and compare them with an extracted release."""
import argparse
import hashlib
from pathlib import Path, PurePosixPath
import stat
import subprocess
import tempfile
import zipfile


def entries(root):
    root = Path(root).resolve()
    result = {}
    for path in sorted(root.rglob("*")):
        if path.is_symlink():
            raise ValueError(f"Release contains a symbolic link: {path}")
        name = path.relative_to(root).as_posix() + ("/" if path.is_dir() else "")
        result[name] = path
    return result


def create(source, destination, seven_zip=None):
    source, destination = Path(source).resolve(), Path(destination).resolve()
    if destination.is_relative_to(source):
        raise ValueError("The ZIP must be outside the release directory")
    files = entries(source)
    with tempfile.TemporaryDirectory(dir=destination.parent) as temp:
        archive_path = Path(temp) / "release.zip"
        if seven_zip:
            # Use 7-Zip's stronger Deflate encoder for the x86 compiler
            # to keep the ZIP within the WinGet package budget.
            compiler = "bin/llgo.exe"
            del files[compiler]
            subprocess.run([seven_zip, "a", "-tzip", "-mm=Deflate", "-mx=9",
                            str(archive_path), compiler], cwd=source, check=True)
        append_files(archive_path, files)
        verify(archive_path, source)
        archive_path.replace(destination)


def append_files(archive_path, files):
    with zipfile.ZipFile(archive_path, "a", compression=zipfile.ZIP_DEFLATED) as archive:
        for name, path in files.items():
            if path.is_dir():
                # DEFLATE produces nonzero compressed data even for empty input.
                # WinGet's pure ZIP checker rejects such directory records.
                info = zipfile.ZipInfo(name)
                info.external_attr = (stat.S_IFDIR | 0o755) << 16 | 0x10
                archive.writestr(info, b"", compress_type=zipfile.ZIP_STORED)
            else:
                # Preserve already-compressed ESP payloads without inflating or
                # recompressing their hard-linked tool aliases.
                method = zipfile.ZIP_STORED if name.endswith('.tar.xz') else zipfile.ZIP_DEFLATED
                archive.write(path, name, compress_type=method)


def digest(stream):
    return hashlib.file_digest(stream, "sha256").hexdigest()


def verify(archive_path, directory):
    expected = entries(directory)
    with zipfile.ZipFile(archive_path) as archive:
        names = set()
        for info in archive.infolist():
            name = info.filename
            if (name in names or "\\" in name or name.startswith("/") or
                    ".." in PurePosixPath(name).parts or name not in expected):
                raise ValueError(f"Unexpected ZIP entry: {name}")
            names.add(name)
            path = expected[name]
            if info.flag_bits & 1 or info.is_dir() != path.is_dir():
                raise ValueError(f"Invalid ZIP entry: {name}")
            if info.is_dir():
                if info.file_size or info.compress_size or info.compress_type != zipfile.ZIP_STORED:
                    raise ValueError(f"ZIP directory must be empty and stored: {name}")
            else:
                with archive.open(info) as packed, path.open("rb") as original:
                    if info.file_size != path.stat().st_size or digest(packed) != digest(original):
                        raise ValueError(f"ZIP file differs from release: {name}")
        if names != set(expected):
            raise ValueError(f"ZIP is missing release entries: {sorted(set(expected) - names)}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("operation", choices=("create", "verify"))
    parser.add_argument("archive", type=Path)
    parser.add_argument("directory", type=Path)
    parser.add_argument("--seven-zip", help="Use this 7-Zip executable to compress bin/llgo.exe")
    args = parser.parse_args()
    if args.operation == "create":
        create(args.directory, args.archive, args.seven_zip)
    else:
        verify(args.archive, args.directory)
    print(f"Verified ZIP contents and directory records: {args.archive.name}")


if __name__ == "__main__":
    main()
