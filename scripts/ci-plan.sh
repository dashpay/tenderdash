#!/usr/bin/env bash
# Prints what a CI run has to do, as GitHub Actions outputs. See .github/workflows/README.md.
#
#   tier      full; checks for a stacked draft; empty when an earlier run of
#             the same commit covers this event, and in the middle of a stack
#   gate      name of the job that sums up the run. Only release lines use the one
#             that branch protection requires: a pull request that moves to
#             another base keeps the results it already has
#   go        true when a changed file can affect Go code, its tests or lint
#   proto     true when a changed file can affect the generated Protobuf code
#   networks  the end-to-end networks to run
#
# HEAD must be a pull request's merge commit, or the pushed commit.
set -euo pipefail

if [ "$GITHUB_EVENT_NAME" != pull_request ]; then
	# A push run can stand in for the pushes before it, so it checks everything.
	# Pull requests already ran dashcore on the merged result.
	printf 'tier=full\ngate=CI gate\ngo=true\nproto=true\nnetworks=rotate\n'
	exit
fi

# Re-running a run by hand always runs it in full.
if [ "$GITHUB_RUN_ATTEMPT" != 1 ]; then ACTION=rerun; fi

# GitHub reports the stack's base as the base of every pull request in a GitHub
# stack. Only the lowest open one merges into it directly.
above_bottom=
if [ -n "${STACK_BASE:-}" ] && [ "$STACK_BASE" != "$PARENT" ]; then above_bottom=true; fi
if [ -n "$above_bottom" ] && [ "$STACK_POSITION" != "$STACK_SIZE" ] && [ "$ACTION" != rerun ]; then
	# The top contains this change, and it runs in full once it is the bottom.
	exit
fi

tier=full
gate='CI gate'
if [[ ! $GITHUB_BASE_REF =~ ^(dev|master|v[0-9]+\.[0-9]+-dev)$ ]]; then
	gate='CI gate (stacked)'
	# A draft stacked on another pull request runs the rest once it is ready.
	if [ "$DRAFT" = true ] && [ "$ACTION" != rerun ]; then tier=checks; fi
elif [ "$ACTION" = ready_for_review ] && [ -z "$above_bottom" ]; then
	# The draft already ran everything. A stack's top may have been a middle one,
	# or not yet part of the stack, when it last ran.
	exit
fi
echo "tier=$tier"
echo "gate=$gate"

range=HEAD^1..HEAD
if [ -n "$above_bottom" ]; then
	# Cover the pull requests below as well: the middle ones did not run. Compare
	# with the commit the stack started from, as its base branch may have moved.
	unshallow=()
	if [ "$(git rev-parse --is-shallow-repository)" = true ]; then unshallow=(--unshallow --filter=blob:none); fi
	git fetch --quiet "${unshallow[@]}" origin "refs/heads/$STACK_BASE"
	range=FETCH_HEAD...HEAD^2
fi
changed=$(git diff --name-only --no-renames "$range")

# Files that decide how CI runs; a change to them runs everything.
ci='^(\.github/(actions/|workflows/(ci|select-runner)\.yml$)|scripts/ci-plan\.sh$)'
# Files that cannot affect Go code, its tests or lint. Anything else, including
# a file this does not recognise, runs the Go checks. Not every data file is
# listed: tests read spec/consensus/*.json and rpc/openapi/openapi.yaml.
ignored='\.(md|rst|png|svg|jpg)$'
ignored+='|^(\.agents|\.claude|\.github|DOCKER|book|docs|networks|scripts/release|scripts/tests)/'
ignored+='|^spec/.*\.(cfg|ivy|py|qnt|sh|tla|toml|yml)$'
ignored+='|^(LICENSE|\.coderabbit\.yaml|\.dockerignore|\.editorconfig|\.gitattributes|\.gitignore)$'

relevant=$(
	grep -vE "$ignored" <<<"$changed" || true
	grep -E "$ci" <<<"$changed" || true
)
matches() { grep -qE "$1" <<<"$relevant"; }

if [ -z "$relevant" ]; then exit; fi
echo go=true
if matches "$ci"'|\.proto$|\.pb\.go$|^buf\.|^go\.mod$'; then echo proto=true; fi

# Unit tests and tools are not part of the node the networks run.
node=$(grep -vE '^scripts/|_test\.go$' <<<"$relevant" || true)
if matches "$ci"'|^test/e2e/' ||
	grep -qE '\.go$|^(go\.mod|go\.sum|Makefile|\.gitmodules|third_party/.*)$' <<<"$node"; then
	networks=dashcore
	# The others run after the merge or daily, unless this changes them.
	if matches "$ci"; then networks+=' rotate'; fi
	for network in rotate blocksync-slow-apply; do
		if [ -f "test/e2e/networks/$network.toml" ] && [[ " $networks " != *" $network "* ]] &&
			matches "^test/e2e/networks/$network\.toml$"; then
			networks+=" $network"
		fi
	done
	echo "networks=$networks"
fi
