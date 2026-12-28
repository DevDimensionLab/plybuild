# Delivery list (`PlyDeliveryList@1`)

`ply delivery list --project <project> --format json` lists the Project's
deliveries, oldest integration first. Repeat `--repo <repo-id>` to select
deliveries from several repositories. The schema is
[ply-delivery-list-v1.schema.json](ply-delivery-list-v1.schema.json).

One delivery carries one Epic repository binding to its target branch:

- A record is written only for a confirmed outcome. `status` is `integrated`
  (integrated and pushed, the repository has no install), `installed`
  (installed, checked and pushed), `install_failed` (integrated locally, not
  pushed; the next `ply delivery accept` continues) or `reverted` (reverted,
  installed, checked and pushed). `pushed_oid` is the commit the delivery last
  pushed.
- `installed_commit` is what the recipe's `installed_commit` last reported, the
  commit that runs. During `install_failed` it may differ from
  `integrated_oid`.
- `title` is the Epic title recorded at delivery. Older records may return
  null.
- `basis` is `approval` or `mandate`. `question_id` names the approving card
  when present. `publication_key` identifies the directly linked review run
  from the approving card or from a publication linked to the delivery.
- `publications` lists existing review packages as `{key, title}`, once per
  key. It includes the directly linked package and packages of cards that
  name at least one of the delivery's `backlog_items`.
- `approved_oid` is the Epic commit the approval or mandate covered;
  `checked_oid` is the Epic commit that was checked and delivered: the
  approved commit, or a merge of the target into it.
- `backlog_items` is empty until deliveries close backlog items.
- `held_open` lists the backlog items the delivery left open because a note
  from outside the work came after an Epic first named them and after their
  agent last assessed them, with the note's number and author. It is absent
  when there are none.

## Recipe (`PlyDeliveryRecipe@1`)

A repository's `ply-delivery.json` in its root gives argv lists run from the
repository root:

```json
{
  "kind": "PlyDeliveryRecipe@1",
  "install": ["scripts/delivery-install"],
  "installed_commit": ["scripts/delivery-install", "--installed-commit"],
  "check": ["make", "check"],
  "check_timeout": "20m"
}
```

`ply delivery accept` waits for its turn among the deliveries to the
repository and holds a place among the heavy jobs of the machine until it
ends; `ply delivery queue` shows who runs and who waits.

When the target branch has commits the Epic lacks, accept first merges the
target into the Epic branch (a merge commit). A conflict ends accept with
`delivery_conflict` and nothing changed.

`check` then runs once in the Epic worktree, before the Epic is integrated. A
delivery goes on only when it exits 0. When it fails or runs past
`check_timeout` (a duration of at least one second; without it the check has
no limit), the target branch is untouched, the Epic worktree stays with the
merge on its branch, and `ply delivery accept` ends with
`delivery_check_failed` or `delivery_check_timeout` and the path of the
check's output, `<project wrapper>/data/deliveries/checks/<delivery id>.log`.
A signal to accept while the check runs (SIGINT, SIGQUIT, SIGTERM, SIGHUP)
stops the check with its whole process group, as at `check_timeout`, before
accept ends with `delivery_check_interrupted` and frees its place.
A check that exits 0 but leaves the Epic worktree with changes Git sees, or
with another commit checked out, counts as failed. After a failed check, the
`check` of the target branch's own recipe runs in a temporary worktree of the
target commit, which is removed afterwards, and the error says whether the
target alone is green, is red (output in `<delivery id>.main.log`) or has no
check; a check that needs local setup a new worktree lacks is red there, and
so is one that exits 0 but changes what Git sees in that worktree.
`PLY_DELIVERY_COMMIT` is the commit being checked. Without `check` nothing is
checked.

Accept holds its place among the machine's heavy jobs while the check runs,
so the check must not ask for a place itself with `ply machine run`: two
deliveries to different repositories can hold both regular places, their
checks then wait for each other, and without `check_timeout` that wait has no
end. `ply delivery revert` takes no place among the heavy jobs; it waits until
a running accept to the same repository has ended.

An approval covers the commit in its review package and clean merges of the
target on top of it; any other commit after the approval needs a new card.
After a failed install a new card for the checked commit continues the
delivery too. A mandate covers the Epic commit accept starts with.

Each accept that reaches the check adds one line to
`<project wrapper>/data/deliveries/checks/<UTC day>.jsonl`: `repo_id`,
`epic_id`, `base_oid` (the target commit), `candidate_oid` (the Epic commit
checked), `queued_at` (when accept began to wait for its turn), `started_at`
(when it got its turn), `ended_at` (when the check ended) and `result`
(`green`, `red`, `timeout`, `interrupted`, `conflict`, or `none` without a
`check`). `main_result` is the result of the target's own check after a
failed one, and null otherwise, also when a check that exited 0 changed the
Epic worktree.

`install` and `installed_commit` come together; `installed_commit` prints the commit that
runs on stdout. The install counts only when `install` exits 0 and
`installed_commit` then reports the commit. The environment has
`PLY_DELIVERY_ID`, `PLY_DELIVERY_BASIS`, `PLY_DELIVERY_OPERATION` (`accept`
or `revert`), `PLY_DELIVERY_COMMIT`, and `PLY_DELIVERY_REAPPROVED` (`1` when
a new godta card continues a stopped install of an accept, else empty);
inherited `PLY_DELIVERY_` variables are dropped. Without the
file a delivery only integrates and pushes. Unknown fields are refused.
