# Delivery list (`PlyDeliveryList@1`)

`ply delivery list --project <project> --format json` lists the Project's
deliveries, oldest integration first. The schema is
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
- `basis` is `approval` (with `question_id` and `publication_key`) or
  `mandate` (both null).
- `backlog_items` is empty until deliveries close backlog items.

## Recipe (`PlyDeliveryRecipe@1`)

A repository's `ply-delivery.json` in its root gives argv lists run from the
repository root:

```json
{
  "kind": "PlyDeliveryRecipe@1",
  "install": ["scripts/delivery-install"],
  "installed_commit": ["scripts/delivery-install", "--installed-commit"]
}
```

`install` and `installed_commit` come together; `installed_commit` prints the commit that
runs on stdout. The install counts only when `install` exits 0 and
`installed_commit` then reports the commit. The environment has
`PLY_DELIVERY_ID`, `PLY_DELIVERY_BASIS`, `PLY_DELIVERY_OPERATION` (`accept`
or `revert`), `PLY_DELIVERY_COMMIT`, and `PLY_DELIVERY_REAPPROVED` (`1` when
a new godta card continues a stopped install of an accept, else empty);
inherited `PLY_DELIVERY_` variables are dropped. Without the
file a delivery only integrates and pushes. Unknown fields are refused.
