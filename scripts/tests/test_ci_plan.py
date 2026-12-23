import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).parents[1] / "ci-plan.sh"
FULL = {"tier": "full", "gate": "CI gate"}
STACKED = "CI gate (stacked)"
GO = {**FULL, "go": "true"}
NODE = {**GO, "networks": "dashcore"}
ROTATE = {**GO, "networks": "dashcore rotate"}
EVERYTHING = {**ROTATE, "proto": "true"}


def git(repo, *args):
    config = ("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false")
    subprocess.run(["git", *config, *args], cwd=repo, check=True, capture_output=True)


class PlanTest(unittest.TestCase):
    def plan(self, *changed, event="pull_request", base="dev", action="synchronize", draft=False):
        with tempfile.TemporaryDirectory() as repo:
            git(repo, "init", "-q")
            git(repo, "commit", "-q", "--allow-empty", "-m", "base")
            for name in changed:
                path = Path(repo, name)
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("changed\n")
            git(repo, "add", "--all", "--force")
            git(repo, "commit", "-q", "--allow-empty", "-m", "change")
            env = {
                "PATH": os.environ["PATH"],
                "GITHUB_EVENT_NAME": event,
                "GITHUB_BASE_REF": base,
                "ACTION": action,
                "DRAFT": str(draft).lower(),
            }
            output = subprocess.run([SCRIPT], cwd=repo, env=env, check=True, capture_output=True, text=True).stdout
        return dict(line.split("=", 1) for line in output.splitlines())

    def test_changed_files(self):
        for changed, want in (
            (["README.md", "docs/rfc/a.md", "spec/ivy-proofs/a.ivy"], FULL),
            ([".github/workflows/docker.yml", "DOCKER/Dockerfile"], FULL),
            (["types/vote.go"], NODE),
            (["README.md", "types/vote.go"], NODE),
            (["types/vote_test.go"], GO),
            (["scripts/wal2json/main.go"], GO),
            (["types/validator_set.go"], NODE),
            (["types/validator_set_test.go"], GO),
            (["test/e2e/networks/rotate.toml"], ROTATE),
            (["test/e2e/networks/blocksync-slow-apply.toml"], {**GO, "networks": "dashcore blocksync-slow-apply"}),
            (["test/e2e/networks/simple.toml"], NODE),
            (["test/e2e/README.md"], FULL),
            (["test/e2e/docker/Dockerfile"], NODE),
            (["Makefile"], NODE),
            (["go.sum"], NODE),
            ([".golangci.yml"], GO),
            ([".mockery.yaml"], GO),
            (["proto/tendermint/types/types.proto"], {**GO, "proto": "true"}),
            (["go.mod", "go.sum"], {**NODE, "proto": "true"}),
            (["third_party/bls-signatures/build.sh"], NODE),
            # Go tests read these.
            (["rpc/openapi/openapi.yaml"], GO),
            (["spec/consensus/consensus-params-commitment-vectors.json"], GO),
            (["a-new-file.bin"], GO),
        ):
            with self.subTest(changed=changed):
                self.assertEqual(self.plan(*changed), want)

    def test_ci_changes_run_everything(self):
        for name in (".github/workflows/ci.yml", ".github/actions/go-env/action.yml", "scripts/ci-plan.sh"):
            with self.subTest(name=name):
                self.assertEqual(self.plan(name, "README.md"), EVERYTHING)

    def test_stacked_draft_defers_until_ready(self):
        for base in ("feat/parent", "v2.1-dev-experiment", "develop"):
            with self.subTest(base=base):
                self.assertEqual(self.plan("types/vote.go", base=base, draft=True)["tier"], "checks")
                self.assertEqual(self.plan("types/vote.go", base=base, action="ready_for_review"), {**NODE, "gate": STACKED})

    def test_draft_into_a_release_line_runs_once(self):
        for base in ("dev", "master", "v2.1-dev"):
            with self.subTest(base=base):
                self.assertEqual(self.plan("types/vote.go", base=base, draft=True), NODE)
                self.assertEqual(self.plan("types/vote.go", base=base, action="ready_for_review"), {})

    def test_push_checks_the_whole_tree(self):
        self.assertEqual(
            self.plan("README.md", event="push", base="", action=""),
            {**GO, "proto": "true", "networks": "rotate"},
        )


if __name__ == "__main__":
    unittest.main()
