# PROTOTYPE, shadow only. The CI checks that .github/workflows/ci.yml runs
# today, declared once so any runner can execute them: the CogOS kernel's node
# first, GitHub Actions second.
#
# While status is "prototype" it gates nothing: cog-ci-shadow
# (internal/cishadow) delivers only to the local shadow store, posts no status,
# check run or comment to GitHub, and is not a required check. It refuses this
# file unless status is "prototype" and delivery is local only.
#
# The runner reads this file from the default branch, never from the commit it
# tests, so a branch cannot rewrite its own checks.
#
# Jobs keep the names of the ci.yml jobs they mirror, so a result can be
# compared with the Actions check run of the same name on the same commit.
# Each job runs in its own fresh checkout, like a separate Actions job.

workflow "ci" {
  version = 1
  status  = "prototype"
  on      = ["push.main"]

  runs_on {
    prefer  = ["kernel", "github-actions"]
    require = ["git", "go"]
  }

  job "build" {
    timeout  = "20m"
    requires = ["go", "gcc"]

    step "vet" {
      run = "go vet -tags fts5 ./..."
    }
    step "build" {
      run = "go build -tags fts5 -o cogos ./cmd/cogos"
    }
    step "build_mcp" {
      run = "go build -tags 'fts5 mcpserver' -o cogos-mcp ./cmd/cogos"
    }
  }

  job "test" {
    timeout  = "45m"
    requires = ["go", "gcc", "rg", "jq"]

    step "unit" {
      run = "go test -tags fts5 -race -count=1 -timeout 20m ./..."
    }
    step "submodules" {
      run = <<-EOT
        set -u
        mods=$(go work edit -json | jq -r '.Use[].DiskPath | select(. != ".")')
        failed=0
        for mod in $mods; do
          echo "== go test $mod/..."
          if ! (cd "$mod" && go build -tags fts5 ./... && go vet -tags fts5 ./... && go test -tags fts5 -race -count=1 ./...); then
            failed=1
          fi
        done
        exit $failed
      EOT
    }
  }

  job "lint" {
    timeout  = "20m"
    requires = ["go", "golangci-lint", "python3", "shellcheck", "make"]

    step "golangci_lint" {
      run = "golangci-lint run"
    }
    step "workflow_shell" {
      run = "python3 -c 'import yaml' && python3 scripts/ci/check-workflow-shell.py"
    }
    step "review_gate_trust" {
      run = "python3 -I scripts/ci/check-review-gate-trust.py && python3 -I scripts/ci/check-review-gate-trust.py --self-test"
    }
    step "shell_hardening" {
      run = "./scripts/check-shell-hardening.sh scripts"
    }
    step "install_guard_coverage" {
      run = "./scripts/check-install-guard-coverage.sh"
    }
    step "install_guard_regression" {
      run = "./scripts/test-refuse-if-running.sh"
    }
    step "prepush_negative_control" {
      run = "make hooks && sh scripts/test-prepush-hook.sh"
    }
    step "public_gate_self_test" {
      run = "python3 ./scripts/cogpublic-guard.py --self-test"
    }
    step "public_gate_deny_regression" {
      run = "python3 ./scripts/test_cogpublic_deny_scanned.py"
    }
    step "public_gate_scan" {
      run = "python3 ./scripts/cogpublic-guard.py"
    }
  }

  job "e2e" {
    timeout  = "15m"
    needs    = ["build"]
    requires = ["go", "gcc", "curl"]

    step "build" {
      run = "go build -tags fts5 -o cogos ./cmd/cogos"
    }
    step "e2e" {
      run = "COGOS_BIN=./cogos ./scripts/e2e-test.sh"
    }
  }

  # Shadow delivery only. Posting results to GitHub is added when the
  # prototype graduates.
  deliver "local" {
    path = ".cog/ci-shadow"
  }
}
