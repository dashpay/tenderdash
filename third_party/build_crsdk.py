#!/usr/bin/env python3
"""Build a base-sdk library from third_party/base-sdk, CPU-portable and static,
and install it (headers, library, pkg-config file) into PREFIX.

Usage: {0} LABEL PREFIX [BAZEL_FLAG...]
  e.g. {0} //pkgs/pkc/ffi/c:dashpkc third_party/dash-pkc

Needs bazelisk ($BAZEL, bazelisk or bazel), rustup (or the pinned rustc), a C
compiler and llvm-ar. $RUST_TARGETS adds rustup targets, e.g. for --platforms.
A PREFIX this script built for the same sources, label and flags is kept.
"""

from __future__ import annotations

import hashlib
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import NoReturn

ROOT = Path(__file__).resolve().parents[1]
SRC = ROOT / "third_party/base-sdk"


def die(msg: str) -> NoReturn:
  sys.exit(f"{sys.argv[0]}: {msg}")


def run(*cmd: str | Path, cwd: Path = ROOT, quiet: bool = False) -> str | None:
  """Returns the output of cmd, or None if it fails and quiet is set."""
  p = subprocess.run(cmd, cwd=cwd, capture_output=quiet, text=True)  # noqa: S603
  if p.returncode and not quiet:
    sys.exit(p.returncode)
  return None if p.returncode else (p.stdout or "").strip()


def main(label: str, prefix: str, *flags: str) -> None:
  dest, git = Path(prefix).resolve(), shutil.which("git") or "false"
  stamp_file = dest / ".build_crsdk"
  old = dest.with_name(f"{dest.name}.old")
  old_ours = (old / stamp_file.name).is_file()
  # A swap interrupted between its two renames leaves the last install at old.
  if old_ours and not dest.exists():
    old.rename(dest)
    old_ours = False
  if dest.is_dir() and any(dest.iterdir()) and not stamp_file.is_file():
    die(f"{dest} is not empty and not built by this script; remove it first")
  if old.exists() and not old_ours:
    die(f"{old} is in the way and not built by this script; remove it first")

  # Only this submodule: base-sdk's own hold test vectors. Outside git (a Docker
  # context), use the sources copied in.
  if run(git, "rev-parse", quiet=True) is not None:
    run(git, "submodule", "update", "--init", SRC)
  if not (SRC / "MODULE.bazel").is_file():
    die(f"no sources in {SRC}; run 'git submodule update --init {SRC}'")

  # The library must match the Go bindings go.mod pins by pseudo-version; a
  # tagged release or a replace directive is not checked.
  have = run(git, "rev-parse", "--short=12", "HEAD", cwd=SRC, quiet=True)
  gomod = ROOT / "go.mod"
  if have and gomod.is_file():
    pat = r"^\s*(?:require\s+)?github\.com/dashpay/base-sdk/\S+ "
    pat += r"v\S*[-.]\d{14}-(\w{12})\b(?!.*=>)"
    pins = set(re.findall(pat, gomod.read_text(), re.M))
    if pins and pins != {have}:
      die(f"base-sdk is at {have}, but go.mod pins {', '.join(sorted(pins))}")

  # Reuse PREFIX only for a clean checkout: the stamp names the commit, which
  # does not cover uncommitted edits, and records them so a later clean
  # checkout never reuses their build.
  script = hashlib.sha256(Path(__file__).read_bytes()).hexdigest()
  dirty = run(git, "status", "--porcelain", "-uno", cwd=SRC, quiet=True)
  stamp = "\n".join([have or "", label, *flags, script, dirty or ""])
  fresh = stamp_file.is_file() and stamp_file.read_text() == stamp
  if have and not dirty and fresh:
    return

  # Install the pinned channel without the development components
  # rust-toolchain.toml lists, which rustup adds when Bazel first runs rustc.
  if rustup := shutil.which("rustup"):
    toml = (SRC / "rust-toolchain.toml").read_text()
    channel = re.search(r'^channel\s*=\s*"([^"]+)"', toml, re.M)
    ch = os.environ["RUSTUP_TOOLCHAIN"] = channel[1] if channel else "stable"
    targets = os.environ.get("RUST_TARGETS", "").split()
    tgt = ["--target", *targets] if targets else []
    run(rustup, "toolchain", "install", ch, "--profile", "minimal", *tgt)

  # Go links for macOS 12 and later; newer objects make ld warn.
  if sys.platform == "darwin":
    os.environ.setdefault("MACOSX_DEPLOYMENT_TARGET", "12.0")

  which = shutil.which
  bazel = os.getenv("BAZEL") or which("bazelisk") or which("bazel")
  if not bazel:
    die("bazelisk not found; install it or set BAZEL")

  # Install into a fresh directory beside PREFIX and swap it in once complete,
  # so a failed or interrupted build keeps the last one. --symlink_prefix=/
  # keeps bazel-* links out of the submodule's work tree.
  opts = "-c opt --//bazel:portable --//bazel:static --symlink_prefix=/"
  opts += " --repo_env=RUSTUP_TOOLCHAIN"
  args = [*opts.split(), *flags, f"{label}.install"]
  dest.parent.mkdir(parents=True, exist_ok=True)
  new = Path(tempfile.mkdtemp(prefix=f".{dest.name}.", dir=dest.parent))
  try:
    new.chmod(0o755)
    run(bazel, "run", *args, "--", f"--destdir={new}", cwd=SRC)
    (new / stamp_file.name).write_text(stamp)
    shutil.rmtree(old, ignore_errors=True)
    if dest.exists():
      dest.rename(old)
    new.rename(dest)
  finally:
    shutil.rmtree(new, ignore_errors=True)
  shutil.rmtree(old, ignore_errors=True)


if __name__ == "__main__":
  if len(sys.argv) < 3:
    sys.exit(__doc__.format(sys.argv[0]))
  main(*sys.argv[1:])
