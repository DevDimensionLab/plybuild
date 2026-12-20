# Schemas

Each directory holds one public contract; its README describes it.

## Consumer registration (`PlyConsumer@1`)

A repository that reads a Ply schema, especially one keeping its own closed copy,
registers it with `ply-consumer.json` in its root:

```json
{
  "kind": "PlyConsumer@1",
  "owner": "<agent>",
  "schemas": [
    {"id": "urn:ply:workflow-human-input-v1", "copy": "internal/humaninput/ply.schema.json"}
  ]
}
```

- `owner` is the agent that answers for the repository.
- `id` is the schema's `$id`; `copy` is the optional path, relative to the
  repository root, of a copy the repository validates with.
- Unknown fields are ignored.

Before a new global `ply` is installed, `scripts/consumer-impact <package>`
compares the installed source commit with the package's, and reports for each
registered repository in the workspace Projects which registered `$id` changed
(`schema_changed`), and files that contain a changed `$id` without being
registered (`unregistered_copy`). A missing file means the repository is no
consumer; an invalid file gives a warning for that repository only. The script
always exits 0.
