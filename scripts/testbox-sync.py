#!/usr/bin/env python3
import argparse
import base64
import json
import os
from pathlib import Path
import subprocess
import tempfile


def git(*args, cwd=None, env=None):
    return subprocess.check_output(["git", *args], cwd=cwd, env=env)


def main():
    parser = argparse.ArgumentParser(description="Generate arguments for the TestBox sync tool")
    parser.add_argument("box")
    parser.add_argument("id", help="A unique operation ID for this workspace snapshot")
    args = parser.parse_args()
    root = os.fsdecode(git("rev-parse", "--show-toplevel").rstrip(b"\n"))
    base = git("rev-parse", "HEAD", cwd=root).decode().strip()
    with tempfile.TemporaryDirectory() as tmp:
        env = dict(os.environ, GIT_INDEX_FILE=str(Path(tmp) / "index"))
        index_tree = git("write-tree", cwd=root).decode().strip()
        git("read-tree", index_tree, cwd=root, env=env)
        git("add", "--all", "--", ".", cwd=root, env=env)
        patch = git("diff", "--cached", "--binary", "--full-index", "--no-color",
                    "--no-ext-diff", "--no-textconv", base, "--", cwd=root, env=env)
    print(json.dumps(dict(box=args.box, id=args.id, base=base, patch_base64=base64.b64encode(patch).decode("ascii"))))


if __name__ == "__main__":
    main()
