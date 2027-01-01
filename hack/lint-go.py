"""Lint the packages containing Go files selected by pre-commit."""
import os
import subprocess
import sys
import tempfile

files = sys.argv[1:]
if not files:
    sys.exit(0)

packages = sorted({"./" + os.path.dirname(path) for path in files})
args = ["golangci-lint", "run", "--concurrency=1"]
if "./test/e2e" in packages:
    args.append("--build-tags=e2e")

# Include Linux-only packages even when committing on macOS. Limit Go helpers too.
os.environ.update(GOOS="linux", GOMAXPROCS="1")
with tempfile.NamedTemporaryFile() as patch:
    subprocess.run(
        ["git", "--literal-pathspecs", "diff", "--cached", "--no-ext-diff",
         "--no-textconv", "--no-color", "--no-renames", "--", *files],
        stdout=patch, check=True,
    )
    # A clean manual run has no staged patch. Keep its package checks enabled.
    if patch.tell():
        args.extend(["--new-from-patch", patch.name, "--whole-files", "--fix"])
    sys.exit(subprocess.call([*args, *packages]))
