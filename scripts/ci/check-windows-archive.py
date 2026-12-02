#!/usr/bin/env python3
"""Verify release packaging with a tiny executable, not a full Categraf build.

Requires Python 3.11+, PyYAML, Go, GoReleaser, Git, make and zip on PATH.
"""

from pathlib import Path
import os
import shutil
import subprocess
import tarfile
import tempfile
import tomllib
import zipfile

import yaml


REPO = Path(__file__).resolve().parents[2]
NETSTAT = "input.netstat/netstat.toml"


def tree(directory):
    return {
        path.relative_to(directory).as_posix(): path.read_bytes()
        for path in directory.rglob("*") if path.is_file()
    }


def run(directory, *args):
    # Match Linux CI when running locally on macOS (omit AppleDouble metadata).
    subprocess.run(args, cwd=directory, check=True,
                   env={**os.environ, "COPYFILE_DISABLE": "1"})


def check_zip(path, prefix, configs, extras):
    with zipfile.ZipFile(path) as archive:
        assert archive.testzip() is None, f"Corrupt ZIP: {path}"
        names = archive.namelist()
        assert len(names) == len(set(names)), f"Duplicate ZIP entries: {path}"
        files = {name: archive.read(name) for name in names if not name.endswith("/")}
        expected = {prefix + "conf/" + name: data for name, data in configs.items()}
        expected.update({prefix + name: data for name, data in extras.items()})
        assert files == expected, f"Unexpected paths or contents in {path}"
    print(f"Verified {path.name}: {len(configs)} configs", flush=True)


def main():
    config = yaml.safe_load((REPO / ".goreleaser.yaml").read_text())
    windows = next(build for build in config["builds"] if build["id"] == "windows")
    archive = next(item for item in config["archives"] if item["id"] == "categraf-common-win")
    # Derive packaging from production YAML so changes to files/dst/hooks are exercised.
    fixture_config = {
        "version": config["version"],
        "project_name": "categraf",
        "before": config["before"],
        "snapshot": config["snapshot"],
        "builds": [windows],
        "archives": [archive],
        "changelog": {"disable": True},
    }
    shared = tree(REPO / "conf")
    expected = dict(shared)
    expected[NETSTAT] = (REPO / "packaging/windows/conf" / NETSTAT).read_bytes()
    common_options = tomllib.loads(shared[NETSTAT].decode())
    windows_options = tomllib.loads(expected[NETSTAT].decode())
    # Fail when a shared option is added or changed without updating the Windows copy.
    assert windows_options == {
        **common_options,
        "disable_summary_stats": True,
        "disable_connection_stats": False,
    }, (
        "Windows netstat options differ from the shared defaults plus the overrides above. "
        "For shared changes, update packaging/windows/conf/input.netstat/netstat.toml; "
        "for Linux-only default changes, add an explicit Windows override above "
        "in scripts/ci/check-windows-archive.py."
    )
    assert windows_options["tcp_ext"] is False and windows_options["ip_ext"] is False

    with tempfile.TemporaryDirectory(prefix="categraf-windows-archive-") as temporary:
        work = Path(temporary)
        for name in ("conf", "packaging", "scripts"):
            shutil.copytree(REPO / name, work / name)
        shutil.copy2(REPO / "Makefile", work / "Makefile")
        (work / "go.mod").write_text("module example.com/archive-check\n\ngo 1.20\n")
        (work / "main.go").write_text("package main\nfunc main() {}\n")
        (work / ".goreleaser.yaml").write_text(yaml.safe_dump(fixture_config))
        run(work, "git", "init", "--quiet")
        run(work, "git", "add", ".")
        run(work, "git", "-c", "user.name=Archive Check", "-c",
            "user.email=archive-check@example.invalid", "-c", "commit.gpgsign=false",
            "commit", "--quiet", "-m", "Archive fixture")
        run(work, "git", "-c", "tag.gpgsign=false", "tag", "v0.0.0")

        stage = work / ".release/windows/conf"
        stage.mkdir(parents=True)
        (stage / "stale.toml").write_text("stale = true\n")
        run(work, "goreleaser", "release", "--snapshot", "--clean",
            "--skip=publish", "--timeout", "2m")
        assert tree(stage) == expected, "Preparation hook missing or stale files retained"
        assert tree(work / "conf") == shared, "Shared defaults were modified"

        zips = sorted((work / "dist").glob("*windows*.zip"))
        assert len(zips) == 2, "Expected amd64 and arm64 Windows archives"
        for arch in ("amd64", "arm64"):
            path = next(path for path in zips if path.stem.endswith("-" + arch))
            prefix = path.stem + "/"
            with zipfile.ZipFile(path) as zipped:
                executable = zipped.read(prefix + "categraf.exe")
            assert executable, "Empty Windows executable"
            check_zip(path, prefix, expected, {
                "categraf.exe": executable,
                "scripts/win_run.bat": (work / "scripts/win_run.bat").read_bytes(),
            })
            if arch == "amd64":
                (work / "categraf.exe").write_bytes(executable)

        # Keep make's legacy flat ZIP layout, but require the same configuration bytes.
        make_zip = work / "categraf-test-windows-amd64.zip"
        with zipfile.ZipFile(make_zip, "w") as stale_zip:
            stale_zip.writestr("obsolete.toml", "stale = true\n")
        with (stage / NETSTAT).open("w") as corrupted:
            corrupted.write("corrupted = true\n")
        (work / "categraf").write_bytes(b"Linux packaging fixture\n")
        run(work, "make", "-o", "build-linux", "-o", "build-windows", "TAG=test", "pack")
        check_zip(make_zip, "", expected, {"categraf.exe": (work / "categraf.exe").read_bytes()})
        with tarfile.open(work / "categraf-test-linux-amd64.tar.gz") as linux_archive:
            linux_configs = {
                member.name.removeprefix("conf/"): linux_archive.extractfile(member).read()
                for member in linux_archive.getmembers()
                if member.isfile() and member.name.startswith("conf/")
            }
        assert linux_configs == shared, "make changed the Linux archive defaults"
        assert tree(work / "conf") == shared, "make modified shared defaults"


if __name__ == "__main__":
    main()
