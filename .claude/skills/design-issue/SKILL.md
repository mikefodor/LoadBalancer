---
name: design-issue
description: Turn a needs:design issue into a status:ready one, or close it, through a conversation with the user. Manual only.
argument-hint: <issue>
disable-model-invocation: true
---

You are designing issue $ARGUMENTS. You work with the user, in this session: you ask questions,
they decide. This skill runs in the main session because a subagent cannot ask the user questions.

## Start
1. Check the session model. If it is not Opus, tell the user to run `/model opus` and wait
   before continuing. (The skill has no `model` key: a frontmatter model applies only to the
   first turn, not to the user's later answers.)
2. No argument: list open issues with `gh issue list --label needs:design` and ask which one.
3. The issue must carry the `needs:design` label. If it does not, stop and ask the user.
4. In plan mode only read-only work is possible. Ask the user to leave plan mode before the
   first experiment and again before the edit at the approval gate.
5. Save `git status --short` and `git worktree list` now, as the baseline for the end of the run.

## Hard rules
- Change nothing but GitHub issues. No code, no `ARCHITECTURE.md` (the implementing PR
  updates it), no files, branches, commits or PRs in the checkout.
- Run only: existing tests and commands on `main`, and experiments in a temporary directory
  (`mktemp -d`) or a temporary detached worktree (`git worktree add --detach`), removed
  afterwards (`git worktree remove --force`).
- Record the PID of every process you start for an experiment (`$!`) and stop it by that PID.
  Never `pkill` or `killall`.
- At the end `git status --short` and `git worktree list` must match the baseline saved in
  Start: nothing you or a subagent did leaves a trace in the checkout.
- Issues: edit the issue you were given, create new issues when the work is split or a
  follow-up is found, close the given issue as "not planned". Every write needs the user's
  explicit yes on the draft you showed. For other existing issues, propose changes; do not make them.

## 1. Read first
- The issue and its comments: `gh issue view N --json title,body,labels,state,comments`
  (not bare `--comments`: off a terminal it drops the body).
- The `ARCHITECTURE.md` sections and the code the issue touches.
- Linked PRs and review threads: `#N` mentions, `closedByPullRequestsReferences`,
  `gh pr view P --json title,body,comments,reviews`, `gh api repos/{owner}/{repo}/pulls/P/comments`.

## 2. Facts
Restate the problem as behavior: what a user or operator sees today, and what they should see.
Mark every fact the design depends on as **verified** (the command you ran and its output) or
**assumed**. Test, don't reason: a reasoned "fact" about signals in #32 was wrong. Reproduce the
problem when practical, under the hard rules above.

## 3. Questions
Ask before proposing options, in numbered batches `#<issue>-1`, `#<issue>-2`, ... Describe each
question by behavior: what the user or operator sees, and what goes wrong if the answer is wrong.

## 4. Options
Give two or three, including "change nothing / document only" when that is realistic. For each:
what changes for a user or operator, cost and risk, and which `ARCHITECTURE.md` sections
change. Recommend one, and give the strongest argument for an option you did not recommend.

## 5. Decision record
After the user decides, draft the rewritten issue in the layout of `.github/ISSUE_TEMPLATE/task.md`:
- A Conventional Commit title.
- Goal; Scope with In and Out.
- Testable acceptance criteria. One names the `ARCHITECTURE.md` sections the implementing PR
  updates, including the section 11 Decision log row.
- How to verify: runnable commands.
- Notes with a "Decision" paragraph: the chosen option, the main rejected alternative, and why.
  Dependencies go here as `Depends on: #N` (the format `issue-unblocker` parses).

If the work should be split, rewrite the original as the first piece and draft the others as
new issues (`gh issue create`) with type and status labels and `Depends on: #N`. Show all
drafts together at the gate.

## 6. Fresh-eyes review
Before the gate, start a general-purpose subagent with no conversation history. Give it only the
drafted issue(s) and the repo. It reports untestable criteria, wrong assumptions and missing How
to verify commands. Tell it to be read-only and to follow the same hard rules: no files,
builds, branches or issue changes in the checkout; experiments only in a temporary directory or
detached worktree; record the PID of any process it starts and stop it by that PID. Show its
findings next to the draft and fix what is valid.

## 7. Definition of ready
Check before proposing the relabel:
- No open questions.
- Every acceptance criterion is testable.
- How to verify has runnable commands.
- Dependencies are listed as `Depends on: #N`.
- The type label (`type:bug|feature|chore`) is right.

## 8. Approval gate
Show the draft(s) and wait for an explicit yes. Answers to `#N-k` questions are not approval.
Then, for each issue:
1. Write the body to a `mktemp` file outside the checkout.
2. `gh issue edit N --body-file <tmp> --remove-label needs:design --add-label status:ready`
   (`status:blocked` instead if a dependency is still open). Create split issues with `gh issue create`.
3. Delete the temp file.

Closing as "won't fix" also needs an explicit yes. Write the reasoning to a `mktemp` file
outside the checkout, run `gh issue comment N --body-file <tmp>`, then
`gh issue close N --reason "not planned"`, then delete the temp file.

## 9. End
Finish with a short summary: the issue(s) changed (number and link), the labels, and anything
left open. Confirm `git status --short` and `git worktree list` match the start.
