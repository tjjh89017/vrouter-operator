---
name: parallel-pr-review
description: Coordinate pull requests that each have one author agent and one independent read-only reviewer, from brief to merge. Use it for several independent changes at once, for one change risky enough to need an independent review, or for a large feature built in small reviewed slices on an integration branch that must reach its destination as one pull request; not for a one-line fix.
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
- Use it for a large feature that must arrive as one pull request. Follow
  the section "Large feature on an integration branch" as well.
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

## Large feature on an integration branch

Follow these steps in order.

1. When to use it. Use it for a feature too large for one reviewable pull
   request that must reach its destination (an upstream repository, or
   `main` of this one) as one pull request. Do not use it for slices that
   are useful and safe on their own. Reason: those go straight to the
   destination as normal pull requests, which is cheaper.
2. Write the split plan before any code. It holds: the destination and its
   base branch; the integration branch name; an ordered list of slices, each
   with scope, files and dependencies; the slices that can run in parallel.
   Each slice is small enough for one review, and builds and passes the
   tests on its own. Put shared interfaces and types in the first slice.
   Reason: later slices then do not collide. The owner approves the plan;
   work starts after that. Reason: the split is a design choice, and a wrong
   split is expensive to undo.
3. Create the integration branch from the current head of the destination's
   base branch. Push it to the owner's own repository or fork. Slice pull
   requests target the integration branch, never the destination. Use the
   merge method of the repository; make no merge commit where the repository
   forbids them. Before the first slice, read the workflow triggers: CI must
   run for a pull request with the integration branch as base, and for a
   push to it. If it does not, say so and agree with the owner how to get
   CI. Reason: a slice without CI is not verified. Do not put a workflow
   change into the feature that the destination does not want.
4. Run each slice through the method above: one author, one independent
   reviewer against the integration branch, fix rounds. Merge into the
   integration branch only with the owner's merge decision. Read the run on
   the integration branch like a run on `main`.
5. Slices that touch the same files run one after the other; the later one
   rebases. No slice merges if it needs a later slice to build or to pass
   tests. Reason: a broken integration branch blocks every other slice. List
   temporary scaffolding (a stub, a flag) in the plan, with the slice that
   removes it. Reason: unlisted scaffolding reaches the destination.
6. Rebase the integration branch onto the destination's base at planned
   points, for example between two groups of slices. Avoid it while slices
   are in review. This rewrites a shared branch: do it only with the owner's
   go-ahead and with `--force-with-lease`. Tell every author, and have every
   open slice rebase. Then run and read CI on the integration branch again.
   Reason: a force-push under an open slice silently invalidates its review.
7. When the last slice is in, one independent reviewer reviews the complete
   diff from the destination's base to the integration branch, as one pull
   request. It checks the interactions between slices, leftover
   scaffolding, dead code, documents, the upgrade path, tests of the whole
   feature, and every "not verified" item of the slice reviews. Its verdict
   names the head SHA. Reason: parts that were each reviewed can still be
   wrong together.
8. Read the destination's contribution rules first: contributing guide,
   sign-off or CLA, commit message style, pull request template, required
   checks. Decide with the owner whether the destination gets the series
   as it is or fewer logical commits. Build the upstream branch as a new
   branch; leave the reviewed integration branch as it is. Reorder or
   combine commits without interactive commands: cherry-pick onto the new
   branch, or use a scripted rebase. Prove that the tree is the same: the
   diff between the integration branch and the upstream branch is empty, and
   CI passes on the upstream branch. Reason: the reviewed code must be the
   code that goes upstream.
9. Hand over to the owner: the upstream branch and its head SHA; a draft
   pull request text in the destination's template (what and why, how it is
   built up commit by commit, how it was tested, what is not verified, what
   it changes for users); the evidence folders. The owner opens the upstream
   pull request. An agent does not open a pull request, comment or push in a
   repository that the owner does not own, unless the owner asks for that
   one action. Reason: the owner speaks for the work upstream. Write no
   private detail in the text.
10. Handle upstream feedback as new small slices on the integration branch,
    with the same author and reviewer steps. Then carry them to the upstream
    branch. Follow the destination's habit for updating a pull request: new
    commits or a rewritten series. Force-push the upstream branch only when
    the owner says so. Reason: a force-push can lose the upstream review
    context.
11. Cost: every slice costs a review and two CI runs. Add the whole-feature
    review and the work of the final series. Choose slices so that there
    are few of them.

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

Split plan:

```text
Destination: <repository>, base branch <branch>, base SHA <sha>.
Integration branch: <owner repository or fork>:<branch>.
CI on the integration branch: <triggers checked; how CI runs>.

| Slice | Scope | Files | Depends on | Parallel group |
|-------|-------|-------|------------|----------------|
| 1     | <shared interfaces and types> | <paths> | none | A |
| 2     | <scope> | <paths> | 1 | B |
| <n>   | <scope> | <paths> | <slices> | <group> |

Scaffolding: <stub or flag> added in slice <n>, removed in slice <m>.
Planned rebase points: <after group A>, <after group B>.
Done for the whole feature: all slices merged; whole-feature review passed
for head SHA <sha>; no scaffolding left; upstream branch has an empty diff
against the integration branch and CI passed on it; pull request text drafted.
```
