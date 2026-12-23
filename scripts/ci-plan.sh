#!/usr/bin/env bash
# Prints what a CI run has to do, as GitHub Actions outputs. See .github/workflows/README.md.
#
#   tier      full; checks for a stacked draft; empty when an earlier run of
#             the same commit covers this event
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

tier=full
gate='CI gate'
if [[ ! $GITHUB_BASE_REF =~ ^(dev|master|v[0-9]+\.[0-9]+-dev)$ ]]; then
	gate='CI gate (stacked)'
	# A draft stacked on another pull request runs the rest once it is ready.
	if [ "$DRAFT" = true ]; then tier=checks; fi
elif [ "$ACTION" = ready_for_review ]; then
	# The draft already ran everything.
	exit
fi
echo "tier=$tier"
echo "gate=$gate"

changed=$(git diff --name-only --no-renames HEAD^1 HEAD)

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
	for network in rotate blocksync-slow-apply consensus-v3-{start,upgrade,reject-witnesses}; do
		if [ -f "test/e2e/networks/$network.toml" ] && [[ " $networks " != *" $network "* ]] &&
			matches "^test/e2e/networks/$network\.toml$"; then
			networks+=" $network"
		fi
	done
	echo "networks=$networks"
fi
