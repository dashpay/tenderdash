"""Offline source, version and alias contracts for Docker publication."""

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

SCRIPT = Path(__file__).resolve().parents[1] / "docker-metadata.py"


class DockerMetadataTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        spec = importlib.util.spec_from_file_location("docker_metadata", SCRIPT)
        cls.module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.module)

    def setUp(self):
        self.scratch = tempfile.TemporaryDirectory()
        self.addCleanup(self.scratch.cleanup)
        self.repo = Path(self.scratch.name)
        self.git("init", "-q", "-b", "dev")
        (self.repo / "DOCKER").mkdir()
        (self.repo / "DOCKER/Dockerfile").write_text(
            'ARG VERSION\nRUN make build-binary VERSION="$VERSION"\n'
        )
        self.git("add", "DOCKER/Dockerfile")
        self.git(
            "commit",
            "-qm",
            "source",
        )
        self.sha = self.git("rev-parse", "HEAD")

    def git(self, *args):
        return subprocess.check_output(
            [
                "git",
                "-C",
                str(self.repo),
                "-c",
                "user.name=Test",
                "-c",
                "user.email=test@example.invalid",
                *args,
            ],
            text=True,
        ).strip()

    def test_explicit_tag_peels_annotated_commit_instead_of_using_dev(self):
        self.git(
            "tag",
            "-am",
            "release",
            "v2.0.0",
        )
        self.git(
            "commit",
            "-qm",
            "later",
            "--allow-empty",
        )
        self.assertEqual(
            self.module.plan("v2.0.0", self.repo),
            {
                "source_sha": self.sha,
                "version": "2.0.0",
                "build_options": "tenderdash,stable",
            },
        )

    def test_invalid_missing_or_legacy_source_fails_closed(self):
        for tag in [
            "latest",
            "v2.0",
            "v02.0.0",
            "v2.0.0\nlatest",
            "v2.0.0-01",
            "v2.0.0+build.1",
        ]:
            with self.subTest(tag=tag), self.assertRaises(ValueError):
                self.module.plan(tag, self.repo)
        with self.assertRaises(subprocess.CalledProcessError):
            self.module.plan("v2.0.0", self.repo)
        (self.repo / "DOCKER/Dockerfile").write_text("RUN make build-binary\n")
        self.git(
            "commit",
            "-qam",
            "legacy",
        )
        self.git("tag", "v2.0.0")
        with self.assertRaises(ValueError):
            self.module.plan("v2.0.0", self.repo)

    def test_cli_writes_bound_metadata_and_accepts_empty_dev_input(self):
        self.git("tag", "v2.0.0-rc.1")
        for inputs, expected in [
            (None, f"unreleased-dev-{self.sha}"),
            ({"tag": None}, f"unreleased-dev-{self.sha}"),
            ({"tag": "v2.0.0-rc.1"}, "2.0.0-rc.1"),
        ]:
            event_path = self.repo / "event.json"
            event_path.write_text(json.dumps({"inputs": inputs}))
            output = self.repo / "output"
            output.write_text("")
            with mock.patch.dict(
                os.environ,
                {
                    "GITHUB_EVENT_PATH": str(event_path),
                    "GITHUB_OUTPUT": str(output),
                },
            ):
                subprocess.run(
                    ["python3", "-B", str(SCRIPT), "plan"], cwd=self.repo, check=True
                )
            self.assertEqual(
                output.read_text(),
                f"source_sha={self.sha}\nversion={expected}\nbuild_options=tenderdash,dev\n",
            )

    digest = "sha256:" + "a" * 64
    tag = "v2.0.0"

    def test_publisher_rejects_changed_source_before_contacting_registries(self):
        event = self.repo / "event.json"
        event.write_text(json.dumps({"inputs": {"tag": self.tag}}))
        with (
            mock.patch.dict(
                os.environ,
                {
                    "GITHUB_EVENT_PATH": str(event),
                    "DIGEST": self.digest,
                    "SOURCE_SHA": self.sha,
                },
            ),
            mock.patch("sys.argv", [str(SCRIPT), "publish"]),
            mock.patch.object(
                self.module, "plan", return_value={"source_sha": "moved"}
            ),
            mock.patch.object(self.module, "inspect") as inspect,
            mock.patch.object(self.module, "publish") as publish,
            self.assertRaisesRegex(ValueError, "source changed"),
        ):
            self.module.main()
        inspect.assert_not_called()
        publish.assert_not_called()

    def image(self):
        return {
            "manifest": {
                "digest": self.digest,
                "manifests": [
                    {
                        "mediaType": "application/vnd.oci.image.manifest.v1+json",
                        "platform": {"os": "linux", "architecture": arch},
                    }
                    for arch in ("amd64", "arm64")
                ],
            },
            "image": {
                f"linux/{arch}": {
                    "os": "linux",
                    "architecture": arch,
                    "config": {
                        "Labels": {
                            "org.opencontainers.image.revision": self.sha,
                            "org.opencontainers.image.version": "2.0.0",
                            "org.dashpay.tenderdash.build-options": "tenderdash,stable",
                        }
                    },
                }
                for arch in ("amd64", "arm64")
            },
        }

    def test_verified_image_is_bound_to_digest_and_supports_attestations(self):
        self.git("tag", self.tag)
        result = self.image()
        result["manifest"]["manifests"].append(
            {
                "mediaType": "application/vnd.oci.image.manifest.v1+json",
                "platform": {"os": "unknown", "architecture": "unknown"},
                "annotations": {"vnd.docker.reference.type": "attestation-manifest"},
            }
        )
        with mock.patch.object(
            self.module, "inspect", return_value=json.dumps(result)
        ) as inspect:
            self.module.verify_image(
                "registry", self.digest, self.module.plan(self.tag, self.repo)
            )
            inspect.assert_called_once_with(f"registry@{self.digest}", "{{json .}}")

    def test_invalid_digest_platform_or_label_rejected(self):
        self.git("tag", self.tag)
        metadata = self.module.plan(self.tag, self.repo)
        with self.assertRaises(ValueError):
            self.module.verify_image("registry", "invalid", metadata)
        for field in (
            "duplicate",
            "missing",
            "platform",
            "mediaType",
            "digest",
            "revision",
            "version",
            "options",
        ):
            result = self.image()
            descriptors = result["manifest"]["manifests"]
            arm = result["image"]["linux/arm64"]
            if field == "duplicate":
                descriptors.append(descriptors[0])
            elif field == "missing":
                del result["image"]["linux/amd64"]
            elif field == "platform":
                arm["architecture"] = "amd64"
            elif field == "mediaType":
                descriptors[1]["mediaType"] = "application/vnd.oci.image.index.v1+json"
            elif field == "digest":
                result["manifest"]["digest"] = "sha256:" + "b" * 64
            else:
                labels = arm["config"]["Labels"]
                del labels[next(key for key in labels if key.endswith(field))]
            with (
                self.subTest(field=field),
                mock.patch.object(
                    self.module, "inspect", return_value=json.dumps(result)
                ),
                self.assertRaises(ValueError),
            ):
                self.module.verify_image("registry", self.digest, metadata)

    def draft(self, **overrides):
        return {
            "tag_name": self.tag,
            "draft": True,
            "target_commitish": "dev",
            "prerelease": False,
            "id": 123,
            "updated_at": "2026-11-25T10:00:00Z",
            **overrides,
        }

    def test_latest_decision_checks_tags_and_paginated_stable_releases(self):
        refs = (
            f"{'a' * 40}\trefs/tags/{self.tag}\n{self.sha}\trefs/tags/{self.tag}^{{}}\n"
        )
        for candidate, latest in [
            ("v1.9.9", True),
            ("v2.0.1-dev.1", True),
            ("v10.0.0", False),
        ]:
            higher = self.draft(
                tag_name=candidate, draft=False, prerelease="-" in candidate
            )
            for pages, remote in [
                ([[higher], [self.draft()]], refs),
                ([[self.draft()]], refs + f"{self.sha}\trefs/tags/{candidate}\n"),
            ]:
                with mock.patch.object(
                    subprocess, "check_output", side_effect=[json.dumps(pages), remote]
                ):
                    self.assertIs(
                        self.module.release_plan(self.tag, self.sha)[2], latest
                    )

    def test_no_hub_write_for_missing_ambiguous_published_or_changed_release(self):
        self.git("tag", self.tag)
        metadata = self.module.plan(self.tag, self.repo)
        expected_draft = "expected exactly one draft"
        for drafts, remote_sha, error in [
            ([], self.sha, expected_draft),
            ([self.draft(), self.draft()], self.sha, expected_draft),
            ([self.draft(draft=False)], self.sha, expected_draft),
            (
                [self.draft(prerelease=True)],
                self.sha,
                "draft prerelease flag disagrees with tag",
            ),
            (
                [self.draft(target_commitish="release_2.0.0")],
                self.sha,
                "the draft target must be dev",
            ),
            (
                [self.draft()],
                "a" * 40,
                "remote release tag no longer resolves to the build commit",
            ),
        ]:
            with (
                self.subTest(drafts=drafts, remote_sha=remote_sha),
                mock.patch.object(
                    subprocess,
                    "check_output",
                    side_effect=[
                        json.dumps([drafts]),
                        f"{remote_sha}\trefs/tags/{self.tag}\n",
                    ],
                ) as read,
                mock.patch.object(subprocess, "run") as run,
                self.assertRaisesRegex(ValueError, error),
            ):
                self.module.publish(self.tag, metadata, self.digest)
            self.assertEqual(read.call_count, 1 if remote_sha == self.sha else 2)
            run.assert_not_called()

    def test_publish_verifies_exact_version_then_aliases_then_same_draft(self):
        for tag in (self.tag, "v2.0.0-dev.1"):
            self.git("tag", tag)
            metadata = self.module.plan(tag, self.repo)
            prerelease = "-" in tag

            def output(args, **kwargs):
                if args[0] == "gh":
                    return json.dumps(
                        [[self.draft(tag_name=tag, prerelease=prerelease)]]
                    )
                return f"{self.sha}\trefs/tags/{tag}\n"

            with (
                mock.patch.object(subprocess, "check_output", side_effect=output),
                mock.patch.object(subprocess, "run") as run,
                mock.patch.object(self.module, "verify_image") as verify,
                mock.patch.object(self.module, "inspect", return_value=self.digest),
            ):
                self.module.publish(tag, metadata, self.digest)
            verify.assert_called_once_with("dashpay/tenderdash", self.digest, metadata)
            commands = [call.args[0] for call in run.call_args_list]
            self.assertEqual(
                commands[0][-2:],
                [
                    f"dashpay/tenderdash:{tag[1:]}",
                    f"ghcr.io/dashpay/tenderdash@{self.digest}",
                ],
            )
            if prerelease:
                self.assertEqual(len(commands), 2)
            else:
                self.assertEqual(
                    commands[1][4:],
                    [
                        "--tag",
                        "dashpay/tenderdash:2.0",
                        "--tag",
                        "dashpay/tenderdash:2",
                        "--tag",
                        "dashpay/tenderdash:latest",
                        f"dashpay/tenderdash@{self.digest}",
                    ],
                )
            self.assertEqual(
                commands[-1],
                [
                    "gh",
                    "api",
                    "--method",
                    "PATCH",
                    "repos/dashpay/tenderdash/releases/123",
                    "-F",
                    "draft=false",
                    "-f",
                    f"make_latest={str(not prerelease).lower()}",
                    "--silent",
                ],
            )

    def test_changed_draft_or_newer_release_stops_before_aliases(self):
        self.git("tag", self.tag)
        metadata = self.module.plan(self.tag, self.repo)
        draft = (123, "timestamp", True)
        for changed in ((456, "timestamp", True), (123, "timestamp", False)):
            with (
                self.subTest(changed=changed),
                mock.patch.object(
                    self.module, "release_plan", side_effect=[draft, changed]
                ),
                mock.patch.object(self.module, "copy_image") as copy,
                mock.patch.object(self.module, "verify_image"),
                mock.patch.object(subprocess, "run") as run,
                self.assertRaisesRegex(ValueError, "draft or latest release changed"),
            ):
                self.module.publish(self.tag, metadata, self.digest)
            copy.assert_called_once_with(
                f"ghcr.io/dashpay/tenderdash@{self.digest}", ["2.0.0"], self.digest
            )
            run.assert_not_called()

    def test_copy_failure_or_change_during_alias_promotion_keeps_draft(self):
        self.git("tag", self.tag)
        metadata = self.module.plan(self.tag, self.repo)
        draft = (123, "timestamp", True)
        for failure in ("copy", "version", "labels", "alias", "latest"):
            plans = [draft, draft, draft]
            if failure == "latest":
                plans[2] = (123, "timestamp", False)
            tags = [self.digest] * 4
            if failure in ("version", "alias"):
                tags[0 if failure == "version" else 3] = "wrong"
            with (
                self.subTest(failure=failure),
                mock.patch.object(self.module, "release_plan", side_effect=plans),
                mock.patch.object(subprocess, "run") as run,
                mock.patch.object(self.module, "inspect", side_effect=tags),
                mock.patch.object(self.module, "verify_image") as verify,
                self.assertRaises((ValueError, subprocess.CalledProcessError)),
            ):
                if failure == "copy":
                    run.side_effect = subprocess.CalledProcessError(1, "docker")
                if failure == "labels":
                    verify.side_effect = ValueError("invalid labels")
                self.module.publish(self.tag, metadata, self.digest)
            self.assertTrue(
                all(call.args[0][0] == "docker" for call in run.call_args_list)
            )

    def test_dev_only_publishes_current_tip_and_no_release(self):
        metadata = self.module.plan("", self.repo)
        with (
            mock.patch.object(
                subprocess, "check_output", side_effect=[self.sha, "old"]
            ),
            mock.patch.object(subprocess, "run") as run,
            mock.patch.object(self.module, "verify_image"),
            mock.patch.object(self.module, "inspect", return_value=self.digest),
        ):
            self.module.publish("", metadata, self.digest)
            with self.assertRaises(ValueError):
                self.module.publish("", metadata, self.digest)
        self.assertEqual(run.call_count, 1)
        self.assertEqual(
            run.call_args.args[0][4:],
            [
                "--tag",
                f"dashpay/tenderdash:sha-{self.sha}",
                "--tag",
                "dashpay/tenderdash:dev",
                f"ghcr.io/dashpay/tenderdash@{self.digest}",
            ],
        )


if __name__ == "__main__":
    unittest.main()
