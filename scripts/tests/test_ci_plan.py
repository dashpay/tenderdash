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


def commit(repo, names, message):
    for name in names:
        path = Path(repo, name)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text("changed\n")
    git(repo, "add", "--all", "--force")
    git(repo, "commit", "-q", "--allow-empty", "-m", message)


class PlanTest(unittest.TestCase):
    def plan(self, *changed, event="pull_request", base="dev", action="synchronize", draft=False,
             below=(), moved=(), parent="", position="", size="", attempt=1):
        with tempfile.TemporaryDirectory() as repo:
            git(repo, "init", "-q")
            git(repo, "commit", "-q", "--allow-empty", "-m", "base")
            git(repo, "branch", "stack-base")
            git(repo, "branch", "merged")
            # As GitHub does, merge each pull request into the merge of the one below.
            for number, names in enumerate((below, changed)):
                commit(repo, names, f"layer {number}")
                git(repo, "branch", f"layer-{number}")
                git(repo, "checkout", "-q", "merged")
                git(repo, "merge", "-q", "--no-ff", "-m", "merge", f"layer-{number}")
                git(repo, "checkout", "-q", f"layer-{number}")
            git(repo, "checkout", "-q", "stack-base")
            commit(repo, moved, "moved")
            git(repo, "checkout", "-q", "merged")
            # As actions/checkout does in ci.yml.
            checkout = Path(repo, "checkout")
            git(repo, "clone", "-q", "--depth=2", f"file://{repo}", checkout)
            env = {
                "PATH": os.environ["PATH"],
                "GITHUB_EVENT_NAME": event,
                "GITHUB_BASE_REF": base,
                "ACTION": action,
                "DRAFT": str(draft).lower(),
                "GITHUB_RUN_ATTEMPT": str(attempt),
                "PARENT": parent or base,
                "STACK_BASE": "stack-base" if size else "",
                "STACK_POSITION": str(position),
                "STACK_SIZE": str(size),
            }
            output = subprocess.run([SCRIPT], cwd=checkout, env=env, check=True, capture_output=True, text=True).stdout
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
                for run in ({"action": "ready_for_review"}, {"draft": True, "attempt": 2}):
                    self.assertEqual(self.plan("types/vote.go", base=base, **run), {**NODE, "gate": STACKED})

    def test_draft_into_a_release_line_runs_once(self):
        for base in ("dev", "master", "v2.1-dev"):
            with self.subTest(base=base):
                self.assertEqual(self.plan("types/vote.go", base=base, draft=True), NODE)
                self.assertEqual(self.plan("types/vote.go", base=base, action="ready_for_review"), {})

    def test_stack_runs_its_bottom_and_top(self):
        node, docs = ["types/vote.go"], ["README.md"]
        bottom = {"parent": "stack-base", "size": 3}
        for position in (1, 2):  # 2 once the first has merged
            with self.subTest(bottom=position):
                self.assertEqual(self.plan(*node, position=position, **bottom), NODE)
        middle = {"parent": "feat/below", "position": 2, "size": 3}
        for action in ("opened", "synchronize", "ready_for_review"):
            for draft in (False, True):
                with self.subTest(action=action, draft=draft):
                    self.assertEqual(self.plan(*node, action=action, draft=draft, **middle), {})
            with self.subTest(rerun=action):
                self.assertEqual(self.plan(*node, action=action, attempt=2, **middle), NODE)
        top = {"parent": "feat/below", "position": 3, "size": 3}
        self.assertEqual(self.plan(*docs, below=node, **top), NODE)
        self.assertEqual(self.plan(*docs, below=docs, **top), FULL)
        self.assertEqual(self.plan(*docs, below=docs, moved=node, **top), FULL)
        self.assertEqual(self.plan(*docs, below=node, moved=node, **top), NODE)
        for attempt in (1, 2):
            with self.subTest(ready_top=attempt):
                self.assertEqual(self.plan(*node, action="ready_for_review", attempt=attempt, **top), NODE)

    def test_push_checks_the_whole_tree(self):
        self.assertEqual(
            self.plan("README.md", event="push", base="", action=""),
            {**GO, "proto": "true", "networks": "rotate"},
        )


if __name__ == "__main__":
    unittest.main()
