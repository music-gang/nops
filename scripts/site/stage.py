"""Prepare the pages of the docs site from the Markdown of the repository.

The pages keep their relative links, so GitHub and the tests in docs/ read them
unchanged. This writes a copy to site-pages/, the docs_dir of mkdocs.yml, where
the root README is the home page, the root CHANGELOG a page, and every link is
rewritten for the site: to another page, or to GitHub when the target is not on
it (examples/, LICENSE, docs/archive/...). Zensical runs no hooks, so this runs
before it.
"""

import re
import shutil
import sys
from pathlib import Path
from posixpath import dirname, join, normpath

import yaml

REPO = "https://github.com/music-gang/nops"
BRANCH = "main"

ROOT = Path(__file__).resolve().parents[2]
OUT = ROOT / "site-pages"

FENCE = re.compile(r"^\s*(```|~~~)")
INLINE_CODE = re.compile(r"(`[^`]*`)")
# [text](target) and src="target" / href="target" in the HTML of the README.
TARGET = re.compile(r"(\]\(|(?:src|href)=\")([^)\"\s]+)")

# The table of contents of the changelog lists the versions only: "Fixes" under
# each one says nothing there. Zensical has one depth for the whole site.
CHANGELOG_STYLE = "\n<style>.md-nav--secondary .md-nav { display: none; }</style>\n"


def site_files():
    """The files of the site: path in the repository -> path on the site.

    docs/README.md is the index of the pages on GitHub, the menu replaces it;
    docs/archive/ is history, not part of the site."""
    files = {"README.md": "index.md", "CHANGELOG.md": "changelog.md", "scripts/site/site.css": "site.css"}
    for page in (ROOT / "docs").glob("*.md"):
        if page.name != "README.md":
            files[f"docs/{page.name}"] = page.name
    for asset in (ROOT / "docs/assets").rglob("*"):
        if asset.is_file():
            files[asset.relative_to(ROOT).as_posix()] = asset.relative_to(ROOT / "docs").as_posix()
    return files


def rewrite_links(markdown, source, files):
    """Rewrite the links of a page, whose path in the repository is source."""
    out, in_fence = [], False
    for line in markdown.split("\n"):
        if FENCE.match(line):
            in_fence = not in_fence
        elif not in_fence:
            # Odd items of the split are inline code: left as they are.
            parts = INLINE_CODE.split(line)
            line = "".join(
                p if i % 2 else TARGET.sub(lambda m: m[1] + site_target(m[2], source, files), p)
                for i, p in enumerate(parts)
            )
        out.append(line)
    return "\n".join(out)


def site_target(target, source, files):
    if "://" in target or target.startswith(("#", "mailto:")):
        return target
    path, hash_, fragment = target.partition("#")
    repo_path = normpath(join(dirname(source), path))
    # Both READMEs stand for the home page.
    if repo_path == "docs/README.md":
        repo_path = "README.md"
    # The pages are all at the root of the site, so its path is the link.
    if repo_path in files:
        return files[repo_path] + hash_ + fragment
    # `zensical build --strict` can't see a broken link once it goes to GitHub.
    if not (ROOT / repo_path).exists():
        sys.exit(f"{source}: broken link to {target}")
    kind = "tree" if (ROOT / repo_path).is_dir() else "blob"
    return f"{REPO}/{kind}/{BRANCH}/{repo_path}{hash_}{fragment}"


def menu_pages(nav):
    """The pages the nav of mkdocs.yml names, at any depth, without the links."""
    if isinstance(nav, str):
        return set() if "://" in nav else {nav}
    items = nav.values() if isinstance(nav, dict) else nav
    return set().union(*(menu_pages(item) for item in items))


def check_menu(files):
    """Fail when the menu and the pages differ: `zensical build --strict` doesn't."""
    # BaseLoader reads the file without running its !!python tags.
    config = yaml.load((ROOT / "mkdocs.yml").read_text(encoding="utf-8"), Loader=yaml.BaseLoader)
    menu = menu_pages(config["nav"])
    pages = {page for page in files.values() if page.endswith(".md")}
    errors = [f"{page} is not in the nav of mkdocs.yml" for page in sorted(pages - menu)]
    errors += [f"the nav of mkdocs.yml names {page}, which doesn't exist" for page in sorted(menu - pages)]
    if errors:
        sys.exit("\n".join(errors))


def main():
    files = site_files()
    check_menu(files)
    if OUT.exists():
        shutil.rmtree(OUT)
    for source, target in files.items():
        (OUT / target).parent.mkdir(parents=True, exist_ok=True)
        if target.endswith(".md"):
            markdown = (ROOT / source).read_text(encoding="utf-8")
            markdown = rewrite_links(markdown, source, files)
            if source == "CHANGELOG.md":
                markdown += CHANGELOG_STYLE
            (OUT / target).write_text(markdown, encoding="utf-8")
        else:
            shutil.copyfile(ROOT / source, OUT / target)


if __name__ == "__main__":
    main()
