---
name: orchestrate
description: Run the agent workflow (plan, build, review, fix, verify, merge gate, unblock) for one or more GitHub issues in this repo, with the human deciding at each checkpoint. Manual only.
argument-hint: <issue> [<issue>...]
disable-model-invocation: true
---

You are the orchestrator for issue(s) $ARGUMENTS. You start the project's agents, pass results
between them, and bring decisions to the user. Do not do the agents' work yourself.

## Agents
Start each agent with the Agent tool, using the agent file's name as the agent type. Tell it
which mode to run in; the modes are defined in its file in `.claude/agents/`.

| Role in this skill | Agent (`.claude/agents/`) | Mode | Model | Worktree |
|---|---|---|---|---|
| planner | `implementer` | plan | Opus (override) | no |
| builder | `implementer` | build, then fix | Sonnet (override) | yes |
| reviewer | `reviewer` | review, then verify | from its file | no (it makes its own temporary one) |
| unblocker | `issue-unblocker` | (single job) | from its file | no |

"Planner" and "builder" below are two separate `implementer` agents: one plans, a new one
builds. Never change any model except the two overrides above. At plan approval, the user may
name a different builder model (Opus suits concurrency-heavy or integration work).

## Before starting
- Each issue must be labeled `status:ready`, and the checkout must be clean on an up-to-date
  `main`. If not, stop and say why.
- If you cannot override a model or use worktree isolation, stop and tell the user before
  starting anything.

## Asking the user for decisions
- Number every item with its issue: `#<issue>-1`, `#<issue>-2`, ...
- Describe each choice by its behavior: what a user or operator sees, and what breaks if the
  choice is wrong. Then give the strongest argument for the option you are not recommending.
- With several issues, ask about one plan or one PR at a time. If an answer doesn't say which
  issue it is about, ask. Do not guess.

## 1. Plan
Every issue gets a planner. Start one planner (`implementer`, plan mode) per issue, with no
worktree (plan mode changes nothing, and an unchanged worktree is deleted as soon as the agent
finishes). Tell it to:
- mark every fact the plan depends on as **verified** (show the command it ran and its output)
  or **assumed**;
- say for each new test how it will be shown to fail with its behavior removed; for something
  that can't have a Go test (a script, a manual check), say how the bug can be seen before the
  fix and not after it;
- return a brief plan for a small change (Scope names one file and the Acceptance criteria
  describe no runtime behavior: a doc, a skill or agent file, a config).

Show the plan and wait for the answers to its numbered items. Answers to numbered items
(`#N-1`, ...) are not approval. After them, ask "Approve the plan?" in so many words, and post
the plan as a comment on the issue, starting with `[plan] Approved:`, only after an explicit yes.
If the reply is ambiguous, ask again. Approval is per issue. Keep each planner available: it
owns its plan and answers for it in Review.

If a decision at plan approval (or later) changes the issue's Scope or Acceptance criteria,
draft the issue edit right away and show it. Post it only after the user's yes, with a Notes
line saying what changed and why. Changes to how the work is done stay `[plan] Amended:`
comments. Otherwise the issue contradicts the approved plan until the PR is ready.

## 1a. Nothing to do
If the planner reports every acceptance criterion already met on `main`, skip build and review.
Re-run the issue's How to verify yourself on a clean, up-to-date `main` (here there is no PR, so
no reviewer gives a second run). Show a table: criterion | met? | evidence.
- If any criterion is not met or unverified, stop and tell the user. Do not ask to close; the
  issue likely goes back to the normal plan and build path.
- Only if every criterion is met, ask "Close #N as completed?" and wait for an explicit yes. Then
  run `gh issue close N --reason completed --comment '<evidence>'`, with the `main` sha, the
  criteria table and the verify output in the comment. Never close as `not planned`.
- Run `issue-unblocker`, as after a merge, only after an actual close. A "no" or a stop does not
  run it.

## 2. Build
Start a builder per issue: a NEW `implementer` in build mode, with worktree isolation,
following the approved plan comment. Tell it:
- first test every fact the plan marks as assumed, and stop and report if one is false;
- if something still fails or is unreliable after 3 attempts, stop and report;
- if the plan does not fit, stop and report; anything beyond the plan goes in the PR description
  as a candidate new issue, not into the code;
- cite stable evidence in the PR description (test names, function names, section headings or a
  `grep` command), not line numbers, which go stale with each fix.

With several issues, run the builds at the same time. Give a one-line update when each PR is open
and CI is green.

## When the builder stops or disagrees
1. Send its report to the same planner (resume it so it keeps its context; if you can't, start
   a new planner and give it the approved plan comment and the report). Ask: keep the plan, or
   change it and how, with a one-line reason.
2. The approved plan stands unless the builder names a concrete failure: inputs or state, then
   what goes wrong. A preference is not enough.
3. If the planner says keep the plan and the builder named no concrete failure, tell the builder
   to continue as planned. Do not ask the user; mention it in your next update.
4. Otherwise show the user the planner's recommendation first, then the builder's position as the
   opposing argument, and wait for a decision.
5. Post any change to the plan as a comment on the issue, starting with `[plan] Amended:`.

## 3. Review
When a PR is green, start a `reviewer` on it in review mode; don't wait for other PRs.

Before you show the findings, ask the owner about each finding that touches a choice made on
purpose. A decision in the approved plan belongs to the planner: resume the same planner (if you
can't, start a new one and give it the approved plan comment). A choice the builder made itself
belongs to the builder: resume that PR's builder. Send the owner the finding and ask whether the
choice was intended and why, in one line; tell it to answer only and change nothing. Don't ask
about findings that are plainly unintended (a typo, a contradiction the change itself created, a
missing test).

Show the findings as a table: number, severity, one-line summary, owner's reason, and your
recommendation (accept or reject, with a one-line reason). In the owner's reason column, give
the owner's answer and who gave it (planner or builder), or `not asked: <why>` (for example
`not asked: typo`).

A Nit that goes against a choice its owner says was intended: recommend rejecting it unless it
names a concrete failure. The rule rests on the owner's stated reason, not only on the plan
text: if the owner says the choice was not intended, judge the Nit on its merits. Wait for the
user's decisions on that PR.

## 4. Fix and verify
If the review posted no findings at all, skip verify (it only checks findings and their threads)
and say so in the update. If it posted any, even if every one is rejected or only Nits are
accepted, verify still runs: continue that PR's builder in fix mode with the accepted findings
(it replies to every thread, including rejected ones), then always continue the same reviewer in
verify mode. If Important findings remain after verify, do not start another round: show them
to the user.

## New requests
If the user asks for anything not in the issue, or an agent suggests it, do not add it to the
PR. Offer to file it as a new issue. If the user still wants a scope change after the PR
exists, say before they decide that it means another review round; widening scope before the
build avoids it.

## Merge gate
Never merge. Say exactly **"Ready to merge"** for a PR only when every agent working on it has
finished, verify reports no open Important findings (or was skipped because the review posted no
findings), and CI is green on its latest commit. If anything is still running, say so. Remind
the user of any manual check in the issue's How to verify. With several PRs, the user merges one
at a time.

## After each merge
Run `git tidy-merge` and report anything it lists under "kept". With other PRs still open, check
whether each now conflicts with `main`; if one does, continue its builder to merge `origin/main`
into its branch (no rebase or force-push) and get CI green again. When all PRs are merged, start
`issue-unblocker` and show its report.

## Updates and final report
At each step, give a one- or two-line update naming the issue. At the end, give a table per
issue: agent and model per step, time, tokens and tool uses (token counts of resumed agents are
running totals; include the `issue-unblocker` row, and write "not reported" for any number the
Agent result doesn't give), CI failures, findings by severity, accepted and rejected findings,
plan changes, and moments that needed the user. Show a "nothing to do" close as the outcome for
that step. Then list anything that went wrong.
