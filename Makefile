.PHONY: test race verify-all materialize-tasks audit-self

test:
	go test -count=1 ./...

race:
	go test -race -count=3 ./...

audit-self:
	go test -v ./cmd/astaudit ./cmd/mempilot

materialize-tasks:
	python3 tasks/setup_task.py --task ALL --out /tmp/go-invariant-bench-workspaces

verify-all: test race
	python3 tasks/setup_task.py --task ALL --out /tmp/go-invariant-bench-verify
	@for t in T01 T02 T03 T04 T05 T06 T07 T08; do \
		echo "=== Checking mutated $$t fails Tier 2 oracle ==="; \
		go run ./cmd/harness -task $$t -timeout 6 \
			-base /tmp/go-invariant-bench-verify/$$t \
			-candidate /tmp/go-invariant-bench-verify/$$t \
			-holdout ./holdout -root . ; \
	done
	rm -rf /tmp/go-invariant-bench-verify
