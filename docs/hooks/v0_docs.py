# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""MkDocs hook: osvbng v0's documentation under /v0/ of the same site.

After this site is built, v0's mkdocs site is fetched from the v0
branch and built into <site_dir>/v0, so every v0 page keeps an address
on docs.osvbng.v6n.io and the host's build (a plain ``mkdocs build``)
needs no change. v0's front-page notice of the coming re-architecture
is replaced in the build by one that says these are v0's docs; the
branch itself is not changed.
"""

import os
import re
import subprocess
import sys
import tempfile

REPO = "https://github.com/veesix-networks/osvbng.git"
V0_URL = "https://docs.osvbng.v6n.io/v0/"
NOTE = (
    "> **These are the docs of osvbng v0** (releases up to v0.16.0, the "
    "`v0` branch). The current documentation is at "
    "[docs.osvbng.v6n.io](https://docs.osvbng.v6n.io/).\n"
)


def on_post_build(config, **kwargs):
    root = os.path.dirname(config["config_file_path"])
    out = os.path.join(config["site_dir"], "v0")
    with tempfile.TemporaryDirectory() as tmp:
        # Fetched by URL: a build host's clone may be shallow,
        # single-branch, or have no remote named origin.
        subprocess.run(["git", "fetch", "--quiet", "--depth", "1", REPO, "v0"], cwd=root, check=True)
        archive = os.path.join(tmp, "v0.tar")
        subprocess.run(["git", "archive", "-o", archive, "FETCH_HEAD", "mkdocs.yml", "docs"], cwd=root, check=True)
        src = os.path.join(tmp, "src")
        os.mkdir(src)
        # tar rather than tarfile: tarfile's extraction filter needs a
        # newer Python than a build host may have.
        subprocess.run(["tar", "-xf", archive, "-C", src], check=True)

        cfg = os.path.join(src, "mkdocs.yml")
        with open(cfg) as f:
            text = f.read()
        with open(cfg, "w") as f:
            f.write(re.sub(r"(?m)^site_url: .*$", "site_url: " + V0_URL, text))

        index = os.path.join(src, "docs", "index.md")
        with open(index) as f:
            lines = f.read().splitlines(keepends=True)
        if lines and lines[0].startswith("> **Note:**"):
            lines = lines[1:]
        with open(index, "w") as f:
            f.write(NOTE + "".join(lines))

        subprocess.run([sys.executable, "-m", "mkdocs", "build", "--quiet", "-d", out], cwd=src, check=True)

    # Every v0 page this site has no page of its own for answers at its
    # old address with a redirect to /v0/, so links into v0's docs from
    # before v1.0.0 keep working. _redirects is read by Cloudflare
    # Pages from the build output; elsewhere it is an unused file.
    site = config["site_dir"]
    rules = []
    for dirpath, _, files in os.walk(out):
        if "index.html" not in files:
            continue
        rel = os.path.relpath(dirpath, out).replace(os.sep, "/")
        if rel == ".":
            continue
        if os.path.exists(os.path.join(site, rel, "index.html")):
            continue
        rules.append("/%s/ /v0/%s/ 301" % (rel, rel))
    with open(os.path.join(site, "_redirects"), "w") as f:
        f.write("\n".join(sorted(rules)) + "\n")
