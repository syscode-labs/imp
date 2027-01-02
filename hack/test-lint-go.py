"""Exercise the Go hook with the same golangci-lint binary as make lint."""
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

hook = Path(__file__).with_name("lint-go.py").resolve()
with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    subprocess.run(["git", "init", "-q"], cwd=root, check=True)
    shutil.copy(".golangci.yml", root)
    (root / "go.mod").write_text("module example.org/hook\n\ngo 1.26.0\n")
    (root / "test/e2e").mkdir(parents=True)
    (root / "unrelated").mkdir()
    (root / "unrelated/broken.go").write_text("package broken\nvar _ = unrelatedError\n")
    sibling = root / "sibling.go"
    original = "package demo\n\nfunc sibling( ) {}\n"
    sibling.write_text(original)
    (root / "one.go").write_text("package demo\n\nfunc one( ) { sibling() }\n")
    (root / "two.go").write_text("package demo\n\nfunc Two() { one() }\n")
    (root / "test/e2e/tagged_test.go").write_text("//go:build e2e\n\npackage e2e\n")
    files = ["one.go", "two.go", "test/e2e/tagged_test.go"]
    subprocess.run(["git", "add", "--", *files], cwd=root, check=True)
    run = [sys.executable, str(hook), *files]
    subprocess.run(run, cwd=root, check=True)
    assert "func one()" in (root / "one.go").read_text()
    assert sibling.read_text() == original
    (root / "two.go").write_text("package demo\n\nfunc Two() { missing() }\n")
    subprocess.run(["git", "add", "two.go"], cwd=root, check=True)
    result = subprocess.run(run, cwd=root, capture_output=True, text=True)
    assert result.returncode != 0 and "undefined: missing" in result.stdout + result.stderr, result
