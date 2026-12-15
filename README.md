Ecosystem QE Golang Test Automation
=======
# Eco-gotests

## Overview
The [eco-gotests](https://github.com/rh-ecosystem-edge/eco-gotests) is the downstream OCP telco/Ecosystem QE framework.
The project is based on golang+[ginkgo](https://onsi.github.io/ginkgo) framework.

### Project requirements
* Go 1.27 or later. The repository prefers Go 1.27.4 as declared in [go.mod](go.mod).
* ginkgo v2.x

## eco-gotests
The  [eco-gotests](https://github.com/rh-ecosystem-edge/eco-gotests) is designed to test a pre-installed OCP cluster which meets the following requirements:

### Mandatory setup requirements:
* OCP cluster installed with version >=4.13

#### Optional:
* PTP operator
* SR-IOV operator
* SR-IOV-fec operator
* RAN DU profile

### Supported setups:
* Regular cluster 3 master nodes (VMs or BMs) 2 workers (VMs or BMs)
* Single Node Cluster (VM or BM)
* Public cloud (AWS)

**WARNING!**: Some test suites of the [eco-gotests](https://github.com/rh-ecosystem-edge/eco-gotests) framework remove existing configuration such as
PtpConfig, SR-IOV, SriovFecClusterConfig configs .

### General environment variables
#### Mandatory:
* `KUBECONFIG` - Path to kubeconfig file. Default: empty
#### Optional:
* Logging with glog

We use glog library for logging in the project. In order to enable verbose logging the following needs to be done:

1. Import `inittools` in your Go file as shown below.

   ```go
   import (
       . "github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
   )
   ```

2. Need to export the following SHELL variable:
> export ECO_VERBOSE_LEVEL=100

##### Notes:

  1. The value for the variable has to be >= 100.
  2. The variable can simply be exported in the shell where you run your automation.
  3. To import `inittools`, place the Go file under `tests/` in the `github.com/rh-ecosystem-edge/eco-gotests` module.
  4. Importing `inittools` also initializes the API client, which is available through `APIClient`.

* Collect logs from cluster with reporter

We use k8reporter library for collecting resource from cluster in case of test failure.
In order to enable k8reporter the following needs to be done:

1. Set `ECO_DUMP_FAILED_TESTS` to `true` as shown below.
> export ECO_DUMP_FAILED_TESTS=true

2. Specify absolute path for logs directory like it appears below. By default /tmp/reports directory is used.
> export ECO_REPORTS_DUMP_DIR=/tmp/logs_directory

* Generation XML reports

We use reportxml library for generating compatible xml reports. 
The reporter is enabled by default and stores reports under `ECO_REPORTS_DUMP_DIR` directory.
To disable `reportxml`, set `ECO_ENABLE_REPORT` to `false`.
> export ECO_ENABLE_REPORT=false


<!-- TODO Update this section with optional env vars for each test suite -->

## How to run

The test-runner [script](scripts/test-runner.sh) is the recommended way for executing tests.

Parameters for the script are controlled by the following environment variables:
- `ECO_TEST_FEATURES`: list of features to be tested ("all" will include all tests). Each feature can be a directory name or a slash-separated path, such as `ran/gitopsztp`; matching subdirectories under tests are included (internal directories are excluded) - _required_
- `ECO_TEST_LABELS`: ginkgo query passed to the label-filter option for including/excluding tests - _optional_ 
- `ECO_VERBOSE_SCRIPT`: prints verbose script information when executing the script - _optional_
- `ECO_TEST_VERBOSE`: executes ginkgo with verbose test output - _optional_
- `ECO_TEST_TRACE`: includes full stack trace from ginkgo tests when a failure occurs - _optional_

It is recommended to execute the runner script through the `make run-tests` make target.

Example:
```
$ export KUBECONFIG=/path/to/kubeconfig
$ export ECO_TEST_FEATURES="ztp kmm" 
$ export ECO_TEST_LABELS='platform-selection || image-service-statefulset'
$ make run-tests                    
Executing eco-gotests test-runner script
scripts/test-runner.sh
ginkgo -timeout=24h --keep-going --require-suite -r --label-filter="platform-selection || image-service-statefulset" ./tests/assisted/ztp ./tests/hw-accel/kmm
```
### Sandbox validation

Install Bash, jq, GNU Coreutils, and the exact Go toolchain declared in
[go.mod](go.mod). From the repository root, run the shared unit test smoke
check or pass the local directories of affected Go packages:

```bash
make fullsend-agent-validation
bash scripts/fullsend-agent-validation.sh ./tests/internal/klogfilter ./tests/internal/reporter
```

Select package directories inside the checkout whose tests run without a
cluster or hardware. Each argument must be a direct, repository-relative
directory path beginning with `./`. The validator checks formatting, runs
vet and unit tests, and reports which packages completed zero tests. It
fails if no tests complete across the selection or if any check fails.
Run its own regression tests with
`bash scripts/fullsend-agent-validation-test.sh`.

The Fullsend agents use the repository code image built from
[.fullsend/Containerfile](.fullsend/Containerfile). The `code`, `fix`, and
`review` agents are pinned to it in [.fullsend/config.yaml](.fullsend/config.yaml),
so all three run with Go 1.27.4, `gofmt`, and golangci-lint 2.15.0 on
`/usr/local/bin`. Review agents can therefore run compile-only checks with the
repository toolchain; the review checkout is the base branch, so check a PR
head from a separate worktree or rely on the PR's build check when available.

# eco-gotests - How to contribute

The project uses a development method - forking workflow
### The following is a step-by-step example of forking workflow:
1) A developer [forks](https://docs.gitlab.com/ee/user/project/repository/forking_workflow.html#creating-a-fork)
   the [eco-gotests](https://github.com/rh-ecosystem-edge/eco-gotests) project
2) A new local feature branch is created
3) A developer makes changes on the new branch.
4) New commits are created for the changes.
5) The branch gets pushed to developer's own server-side copy.
6) Changes are tested.
7) A developer opens a pull request(`PR`) from the new branch to
   the [eco-gotests](https://github.com/rh-ecosystem-edge/eco-gotests).
8) The pull request gets approved from at least 2 reviewers for merge and is merged into
   the [eco-gotests](https://github.com/rh-ecosystem-edge/eco-gotests) .

# Team Documentation
| Name             | README                                     |
|------------------|--------------------------------------------|
| Assisted ZTP     | [README](tests/assisted/ztp/README.md)     |
| CNF Core Network | [README](tests/cnf/core/network/README.md) |
| HW Accelerators  | [README](tests/hw-accel/README.md)         |
| CNF vRAN         | [README](tests/cnf/ran/README.md)          |

# eco-tests - Project structure
    .
    ├── config                             # config files
    ├── images                             # container images artifacts: Dockerfile ?
    ├── scripts                            # makefile scripts
    ├── tests                              # test cases directory
    │   ├── internal                       # common packages used across framework
    │   │   ├── params                     # common constant and parameters used across framework
    │   │   └── config                     # common config struct used across framework
    │   ├── cnf                            # cnf group test folder
    │   │   ├── network                    # networking test suites directory
    │   │   │   ├── cni                    # cni test suite directory 
    │   │   │   │   ├── internal           # internal packages used within cni test suite
    │   │   │   │   │    └── tsparams      # cni test suite constants and parameters package
    │   │   │   │   └── tests              # cni tests directory
    │   │   │   │        ├── common.go     # ginkgo common cni test functions
    │   │   │   │        ├── sysctl        # sysctl test cases
    │   │   │   │        │   ├──api.go     # api test cases
    │   │   │   │        │   ├──common.go  # common sysctl ginkgo function
    │   │   │   │        │   └──e2e.go     # e2e sysctl test cases
    │   │   │   │        └── vrf           # vrf test cases
    │   │   │   ├── dummy                  # dummy test suite directory 
    │   │   │   └── internal               # networking internal packages 
    │   │   │       └── netparam           # networking constants and parameters
    │   │   ├── internal                   # cnf internal packages 
    │   │   │   └── cnfparams              # cnf constants and parameters
    │   │   └── compute                    # compute test suites folder
    │   ├── external                       # external test cases from partners
    │   └── system                         # system group test folder
    └── vendor                             # Dependencies folder
### Code conventions
#### Lint
Push requested are tested in a pipeline with golangci-lint. It is advised to add [Golangci-lint integration](https://golangci-lint.run/usage/integrations/) to your development editor. It's recommended to run `make lint` before uploading a PR.

#### Commit Message Guidelines
There are two main components of a Git commit message: the title or summary, and the description. The commit message title is limited to 72 characters, and the description has no character limit.

Commit title format has two parts: 
1. Team name: Example - "cnf network" or "hw-accel" 
2. Short summary of code changes: Example - "added deployment test".

If a PR changes multiple team's directories or common infrastructure code, then instead of the team name, simply add "infra". Follow similar naming rules when adding changes to README (readme:) or github ci (ci:) files.

Commit message examples:
```text
infra: func defineNetwork moved to global net package"
readme: added commit message convention"
ci: added new deployment job
cnf network: added set func to cluster pkg
```

Please notice: Don't use internal test IDs and capital letters in commit message.

Commit description explains a changes in details if it's needed.

#### Functions format
If the function's arguments fit in a single line - use the following format:
```go
func Function(argInt1, argInt2 int, argString1, argString2 string) {
    ...
}
```

If the function's arguments don't fit in a single line - use the following format:
```go
func Function(
    argInt1 int,
    argInt2 int,
    argInt3 int,
    argInt4 int,
    argString1 string,
    argString2 string,
    argString3 string,
    argString4 string) {
    ...
}
```
One more acceptable format example:
```go
func Function(
    argInt1, argInt2 int, argString1, argString2 string, argSlice1, argSlice2 []string) {
	
}
```

### Common issues:
* If the automated commit check fails - make sure to pull/rebase the latest change and have a successful execution of 'make lint' locally first.


### Update eco-goinfra modules - How to:
1. In the left pane locate the "Eco-GoInfra Module Bump" action here: https://github.com/rh-ecosystem-edge/eco-gotests/actions
2. Click on "Run workflow" in the right pane and run the workflow against the main branch (should take a few minutes to complete)
3. Click on the last executed workflow, then click on the "Label created PR" job and expand the "Label PR based on CI result" step
4. Copy the link to the created pull request and paste it in your browser.
5. Merge the pull request after passing the automated checks on it

#### Note: To start using the new package for the first time:
1. Add it to the import section of your test
2. Run `go mod vendor`

### Depending on an unmerged eco-goinfra change

When an eco-gotests change needs an eco-goinfra change that is still open (not yet merged
into eco-goinfra `main`), reference the eco-goinfra PR from your eco-gotests PR so CI builds
against it:

1. Add a `Depends-On:` line to your eco-gotests **PR description**, pointing at the eco-goinfra PR:
   ```
   Depends-On: https://github.com/rh-ecosystem-edge/eco-goinfra/pull/<number>
   ```
2. The `eco-goinfra integration` check detects this and vets eco-gotests against the referenced
   eco-goinfra branch instead of `main`, so the check reflects the real build.
3. Merge the eco-goinfra PR first, then update the vendored copy via the
   "Update eco-goinfra modules" steps above so `main` matches. Only merge the eco-gotests PR
   after that — otherwise `main` will not contain the eco-goinfra change and will fail to build.

To bypass the integration check entirely (e.g. an unrelated, temporary failure), add the
`ignore-dep-check` label to the eco-gotests PR. Use sparingly.

### Editing `.claude`

When editing the repo's `.claude` directory, please be aware that this is a shared repo between multiple teams. Use `CLAUDE.local.md` and `.claude/settings.local.json` to store your local configuration so it does not affect others working in this repo.

All skills should have the `disable-model-invocation: true` flag set in the YAML frontmatter so that team-specific skills do not interfere with each other.

Subagents are strongly discouraged since they cannot be split along team boundaries.
