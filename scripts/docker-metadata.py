#!/usr/bin/env python3
"""Bind Docker publication metadata to a validated source commit."""

import argparse
import json
import os
from pathlib import Path
import re
import subprocess


RELEASE_TAG = re.compile(
    r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?"
)
STAGING_IMAGE = "ghcr.io/dashpay/tenderdash"
HUB = "dashpay/tenderdash"
RELEASES = "repos/dashpay/tenderdash/releases"
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")


def release_version(tag):
    match = RELEASE_TAG.fullmatch(tag)
    if not match or len(tag) > 128:
        raise ValueError("expected an existing vX.Y.Z[-prerelease] release tag")
    suffix = match[4]
    if suffix and any(
        part.isdigit() and len(part) > 1 and part[0] == "0"
        for part in suffix.split(".")
    ):
        raise ValueError("numeric prerelease identifiers cannot have leading zeroes")
    return tuple(int(match[i]) for i in (1, 2, 3)), suffix


def plan(tag, repo=Path(".")):
    def git(*args):
        return subprocess.check_output(
            ["git", "-C", str(repo), *args], text=True
        ).strip()

    if tag:
        _, suffix = release_version(tag)
        source = git("rev-parse", "--verify", f"refs/tags/{tag}^{{commit}}")
        version = tag[1:]
        options = "tenderdash,dev" if suffix else "tenderdash,stable"
    else:
        source = git("rev-parse", "HEAD")
        version = f"unreleased-dev-{source}"
        options = "tenderdash,dev"
    dockerfile = git("show", f"{source}:DOCKER/Dockerfile")
    if not re.search(r"^ARG VERSION(?:=.*)?$", dockerfile, re.MULTILINE):
        raise ValueError(
            "source lacks explicit Docker VERSION support; use a reviewed legacy publishing path"
        )
    return {"source_sha": source, "version": version, "build_options": options}


def inspect(image, template):
    return subprocess.check_output(
        ["docker", "buildx", "imagetools", "inspect", image, "--format", template],
        text=True,
        timeout=120,
    ).strip()


def verify_image(repository, digest, metadata):
    """Check both descriptors and configs. Buildx collapses duplicate platforms."""
    if not DIGEST.fullmatch(digest):
        raise ValueError("invalid image digest")
    image = f"{repository}@{digest}"
    result = json.loads(inspect(image, "{{json .}}"))
    index = result["manifest"]
    if index["digest"] != digest:
        raise ValueError("unexpected index digest")
    platforms = []
    for descriptor in index["manifests"]:
        if descriptor["mediaType"] not in (
            "application/vnd.oci.image.manifest.v1+json",
            "application/vnd.docker.distribution.manifest.v2+json",
        ):
            raise ValueError("index must reference image manifests directly")
        platform = descriptor["platform"]
        name = f"{platform['os']}/{platform['architecture']}"
        if (
            name == "unknown/unknown"
            and descriptor.get("annotations", {}).get("vnd.docker.reference.type")
            == "attestation-manifest"
        ):
            continue
        platforms.append(name)
    images = result["image"]
    if sorted(platforms) != ["linux/amd64", "linux/arm64"] or sorted(images) != sorted(
        platforms
    ):
        raise ValueError(
            "expected exactly one image for each of linux/amd64 and linux/arm64"
        )
    expected = {
        "org.opencontainers.image.revision": metadata["source_sha"],
        "org.opencontainers.image.version": metadata["version"],
        "org.dashpay.tenderdash.build-options": metadata["build_options"],
    }
    for platform, config in images.items():
        if f"{config['os']}/{config['architecture']}" != platform:
            raise ValueError("platform does not match its config")
        labels = config["config"]["Labels"]
        if any(labels.get(key) != value for key, value in expected.items()):
            raise ValueError(f"{platform} labels do not match the build")


def release_plan(tag, source):
    """Resolve the current draft and prospective latest release under the publish lock."""
    numbers, suffix = release_version(tag)
    pages = json.loads(
        subprocess.check_output(
            ["gh", "api", "--paginate", "--slurp", f"{RELEASES}?per_page=100"],
            timeout=120,
        )
    )
    releases = [item for page in pages for item in page]
    matches = [item for item in releases if item["tag_name"] == tag]
    if len(matches) != 1 or matches[0]["draft"] is not True:
        raise ValueError(f"expected exactly one draft for {tag}")
    draft = matches[0]
    # GitHub may require Workflows write access for other release targets.
    # The existing tag independently pins the source commit.
    if draft["target_commitish"] != "dev":
        raise ValueError("the draft target must be dev")
    if draft["prerelease"] is not bool(suffix):
        raise ValueError("draft prerelease flag disagrees with tag")

    remote = subprocess.check_output(
        ["git", "ls-remote", "--tags", "origin", "refs/tags/v*"], text=True, timeout=120
    )
    refs = {
        ref.removeprefix("refs/tags/"): sha
        for sha, ref in (line.split() for line in remote.splitlines())
    }
    if refs.get(tag + "^{}", refs.get(tag)) != source:
        raise ValueError("remote release tag no longer resolves to the build commit")

    # A higher stable version blocks all aliases, even if its release or tag
    # alone is visible. Move GitHub latest and Docker aliases together.
    candidates = set(refs) | {
        item["tag_name"]
        for item in releases
        if not item["draft"] and not item["prerelease"]
    }
    latest = not suffix
    for candidate in candidates:
        try:
            version, prerelease = release_version(candidate)
        except ValueError:
            continue
        if not prerelease and version > numbers:
            latest = False
    return draft["id"], draft["updated_at"], latest


def copy_image(image, tags, digest):
    args = ["docker", "buildx", "imagetools", "create"]
    for tag in tags:
        args.extend(["--tag", f"{HUB}:{tag}"])
    subprocess.run([*args, image], check=True, timeout=900)
    for tag in tags:
        if inspect(f"{HUB}:{tag}", "{{.Manifest.Digest}}") != digest:
            raise ValueError(f"Docker Hub tag {tag} has an unexpected digest")


def publish(tag, metadata, digest):
    source = metadata["source_sha"]
    image = f"{STAGING_IMAGE}@{digest}"
    if not tag:
        tip = subprocess.check_output(
            ["git", "ls-remote", "--exit-code", "origin", "refs/heads/dev"],
            text=True,
            timeout=120,
        ).split()[0]
        if source != tip:
            raise ValueError("dev advanced since dispatch")
        copy_image(image, [f"sha-{source}", "dev"], digest)
        verify_image(HUB, digest, metadata)
        return

    draft = release_plan(tag, source)
    release_id, _, latest = draft
    copy_image(image, [metadata["version"]], digest)
    verify_image(HUB, digest, metadata)
    if release_plan(tag, source) != draft:
        raise ValueError("draft or latest release changed during publication")
    if latest:
        major, minor, _ = metadata["version"].split(".")
        copy_image(f"{HUB}@{digest}", [f"{major}.{minor}", major, "latest"], digest)
        if release_plan(tag, source) != draft:
            raise ValueError("draft or latest release changed during alias promotion")

    # Update only publication status and latest. Keep prerelease, assets and notes.
    subprocess.run(
        [
            "gh",
            "api",
            "--method",
            "PATCH",
            f"{RELEASES}/{release_id}",
            "-F",
            "draft=false",
            "-f",
            f"make_latest={str(latest).lower()}",
            "--silent",
        ],
        check=True,
        timeout=120,
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["plan", "verify", "publish"])
    args = parser.parse_args()
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
    tag = (event.get("inputs") or {}).get("tag") or ""
    metadata = plan(tag)
    if args.command == "plan":
        with Path(os.environ["GITHUB_OUTPUT"]).open("a") as output:
            for key, value in metadata.items():
                output.write(f"{key}={value}\n")
        return

    digest = os.environ["DIGEST"]
    if args.command == "publish" and metadata["source_sha"] != os.environ["SOURCE_SHA"]:
        raise ValueError("source changed since build")
    verify_image(STAGING_IMAGE, digest, metadata)
    if args.command == "publish":
        publish(tag, metadata, digest)
    with Path(os.environ["GITHUB_STEP_SUMMARY"]).open("a") as output:
        repository = HUB if args.command == "publish" else STAGING_IMAGE
        output.write(
            f"Verified `{repository}@{digest}` for `{tag or 'dev'}` "
            f"at `{metadata['source_sha']}` on linux/amd64 and linux/arm64.\n"
        )


if __name__ == "__main__":
    main()
