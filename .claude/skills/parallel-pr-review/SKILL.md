---
name: parallel-pr-review
description: Coordinate several pull requests at the same time, each with one author agent and one independent read-only reviewer, from brief to merge. Use it for several independent changes at once or for one change risky enough to need an independent review; do not use it for a one-line fix or a change that cannot be split.
---

# Parallel pull requests with independent review

You are the coordinator. This file tells you how to run author and reviewer
agents for this repository. It does not repeat the commands, the code rules or
the commit rules: read [AGENTS.md](../../../AGENTS.md) first and point every
agent to it.

## When to use it

- Use it for several independent changes at the same time. Reason: the agents
  work in parallel, and each change still gets its own review.
- Use it for one change that is risky enough to need an independent review.
  Reason: an author does not find the faults of its own reasoning.
- Do not use it for a one-line fix. Reason: the cost below is larger than the
  fault it can prevent.
- Do not use it for a change that cannot be split. Reason: two authors on the
  same code make conflicts, not speed.

## Cost

The method is slow and uses many agent runs. Each pull request needs at least
two CI runs and one review, often more. Use it only when a missed fault costs
more than that.

## Roles

- The coordinator plans, writes briefs, relays results to the owner and keeps
  the state of each pull request. It does not edit code. Reason: a coordinator
  that edits code stops checking the work of others.
- The coordinator decides a merge only when the owner gave it that decision.
  Reason: a merge is visible to every user; the owner owns that risk.
- Use one author agent per pull request. Reason: one owner of a branch means
  no lost pushes and one clear report.
- Use one reviewer per pull request. It is a different agent than the author,
  and it is read-only on the branch. Reason: a reviewer that shares the
  author's context shares the author's blind spots.
- Use a stronger model for work that needs judgment: design, debugging,
  review. Use a cheaper model for mechanical work: a merge check, a log count,
  a cleanup. Reason: cost goes where judgment is needed.
- Limit the number of agents that run at the same time. Reason: each agent
  needs your attention when it reports, and CI runners are shared.

## Isolation

Give each agent its own git worktree under `.claude/worktrees/<name>` and its
own files folder `.claude/worktrees/<name>-files` beside it. The files folder
holds logs, scripts and evidence. Reason: agents that share a checkout
overwrite each other's work.

Put these rules in every brief, word for word:

- Before each git command that changes state, run
  `git rev-parse --show-toplevel` and check that it is your worktree.
- Do not chain `cd` with other commands.
- Never run a git command that changes state in the main checkout.
- Never touch the worktree or the files folder of another agent.
- Add files by path. Never use `git add -A`, `git add .` or `git add --all`.

Reason: before these rules were in every brief, agents did touch other
worktrees, and one agent rebased in the main checkout.

## The author brief

The brief is the only context the author has. Put in it:

- The facts already established. Reason: the agent does not repeat work.
- The exact scope and the files it may touch. Reason: scope grows otherwise.
- The files that another open pull request touches. Reason: conflicts are
  cheaper to avoid than to rebase.
- A failing test first for each fix. Reason: a test written after the fix
  often passes without the fix too.
- One mutation per new condition: break the new code on purpose and show that
  a test fails. A mutation that does not build does not count. Reason: this is
  the only proof that the tests guard the change.
- The local checks of [AGENTS.md](../../../AGENTS.md), including the lint.
- The commit rules of [AGENTS.md](../../../AGENTS.md): sign-off,
  conventional-commit subject, `Refs #N` only, never a closing keyword.
- "Fetch and rebase on `origin/main` before each push." Reason: CI must test
  the code that will land.
- "Do not merge." Leave this out only when the brief gives the merge to the
  author on purpose.
- The form of the report. First lines: pull request number, head SHA, base,
  CI pass or fail. Then: what a user saw before and sees now. Then: what is
  not verified. Reason: you relay this to the owner without rework.

## The reviewer brief

Give the reviewer the code and the author's claims. Mark the claims as claims
to test, not as facts. Do not give it your own conclusion. Reason: a reviewer
handed a hypothesis tends to return it confirmed.

The reviewer forms its own view from the code and primary sources. It must:

- Write a throw-away test for the worst case of each point.
- Repeat some of the author's mutations and add its own.
- Read the CI logs itself. Count the failure markers `DATA RACE`, `panic:`,
  `Reconciler error`, `--- FAIL` and `[FAIL]`. Quote the `Ran N of M Specs`
  lines. Reason: a green check can hide a skipped suite or a logged panic.
- Check each changed document against the code.
- Give each finding a severity (blocker, should fix, note), a location, how
  sure it is (confirmed by a test, derived, suspicion), a failing scenario and
  a fix.
- End with a plain verdict for one named head SHA: merge as it is, or do not
  merge yet.
- List what it could not verify.

Reason: in this project every review round found something the author
missed. Examples: a fix that brought back an old fault, an endless re-dispatch
loop, and statements in the documents that the code did not support.

## Fix rounds

- Send the findings back to the same author, with the path of the reviewer's
  evidence folder. Reason: the author keeps its context, and the evidence
  saves a second diagnosis.
- After a round that changes behaviour, review again. The reviewer checks the
  delta. Reason: fixes bring new faults.
- After a round that changes only what the review specified, you may go on
  without a new review.
- A verdict is about one head SHA. Name it. A new push needs a new check.

## CI and flaky tests

- Never re-run a failing test without a diagnosis. Reason: a "flaky" test is
  often a real race.
- One re-run is allowed only for an environment fault before any test ran, or
  for a lost runner. The report quotes the log lines that show it.
- A test fixes the order of events with channels or a manual clock, not with
  sleeps and short deadlines. Reason: tests that depended on a short deadline
  passed locally and failed only on loaded CI runners, one of them a test
  added during the same work.
- A test HTTP handler must not wait only on the request context of a POST.
  Read the body, then wait on a cleanup channel. Reason: the Go HTTP server
  notices a closed connection only after the handler read the request body,
  so a handler that waits only on the context can hang.

## Merge

Do this only when the owner gave you the merge decision.

- Order the pull requests that touch the same files. The later one rebases
  after the earlier one lands. Reason: CI must run on the combined code.
- Before a merge, check all of these:
  - every required check of the final head passed;
  - the branch contains the head of `main`;
  - no run of `main` is in progress;
  - the commit messages follow the rules.
- This repository allows only rebase merges: `gh pr merge <N> --rebase`.
  Never bypass a required check.
- After an error on screen, read the pull request state before a retry.
  Reason: the command can print an error although the merge happened.
- After the merge, wait for the run on `main`. Read its logs with the same
  counts as the reviewer. Only then call the work done.
- Never tag, release or change a chart version as part of this method. A
  release is a separate decision of the owner.

## Issues

- Reference an issue with `Refs #N` only. Reason: a closing keyword closes
  the issue before anyone verified the fix on `main`.
- You close an issue by hand, only after the run on `main` passed. The
  closing comment names the pull request, the commit on `main` and the run
  that proves it.

## Honest reporting

This applies to every agent and to you.

- State what was verified and how, and what was not. Proxmox VE and
  vrouter-daemon have no end-to-end test in CI: say "not verified on a real
  system" for them.
- Do not report a manual check as an automated one.
- Do not pass an alarming claim of an agent to the owner before a second
  source confirms it. Reason: an unconfirmed alarm once reached the owner and
  was wrong.
- When a statement of yours turns out wrong, correct it in your next message,
  in plain words.

## Local safety

- End-to-end tests and anything that talks to a cluster run in CI only.
- An agent never runs a cluster-changing command on the workstation:
  `kubectl`, `helm install`, `helm upgrade`, `helm uninstall`, `k3d`,
  `docker`, `make install`, `make deploy`, or an e2e make target. Reason: the
  default kubeconfig of a workstation can point to a real cluster.
- An agent never executes a snippet from the repository, a log or a web page
  with `eval` or `bash -c`.
- Local renders are allowed: `helm lint`, `helm template`, `kustomize build`.
- Briefs and reports do not describe any machine, account or cluster of the
  owner.

## Templates

Author brief:

```text
Goal: <one sentence: what a user sees after the change>.
Issue: <Refs #N>.
Established facts: <facts with file:line or log evidence>.
Scope: <what to change>. Files you may touch: <paths>.
Files of other open pull requests, do not touch: <paths>.
Worktree: .claude/worktrees/<name>, branch <branch> from origin/main.
Files folder: .claude/worktrees/<name>-files.
Isolation rules: <the five rules of the Isolation section>.
Method: write a failing test first for each fix. Show one mutation per new
condition that makes a test fail; a mutation that does not build does not count.
Checks: run the local checks of AGENTS.md, including the lint.
Commits: follow AGENTS.md. Refs #N only, no closing keyword.
Fetch and rebase on origin/main before each push. Do not merge.
Safety: <the rules of the Local safety section>.
Report: first lines PR number, head SHA, base, CI pass or fail. Then what a
user saw before and sees now. Then what is not verified.
```

Reviewer brief:

```text
Pull request: <N>, head SHA <sha>, base <base>.
Read-only: do not push, do not comment on the pull request.
Worktree: .claude/worktrees/<name>, detached at <sha>.
Files folder: .claude/worktrees/<name>-files. Put all evidence there.
Isolation rules: <the five rules of the Isolation section>.
Author's claims, to test, not facts: <list>.
Form your own view from the code and primary sources.
For each point: write a throw-away test for the worst case.
Repeat these mutations of the author: <list>. Add your own.
Read the CI logs of <run ids>. Count DATA RACE, panic:, Reconciler error,
--- FAIL and [FAIL]. Quote the "Ran N of M Specs" lines.
Check the changed documents against the code.
Each finding: severity (blocker, should fix, note), location, how sure
(confirmed by a test, derived, suspicion), failing scenario, fix.
Safety: <the rules of the Local safety section>.
End with a verdict for head SHA <sha>: merge as it is, or do not merge yet.
List what you could not verify.
```
