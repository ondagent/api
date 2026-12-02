# Approved production baseline for the Onda Container App.
# Refuses to promote an image onto an app whose template drifted from it.
#
# An env entry is taken from "value" when it is non-empty, and from "secretRef"
# otherwise. Azure returns `"value": ""` next to `"secretRef"` for Key
# Vault-backed secrets, and an empty string is truthy in jq, so reading .value
# first made a secret-backed DATABASE_URL look like plain text.
#
# The check must keep failing for: a non-postgres backend, a pool other than 5,
# execution enabled, a mode other than paper, an agent other than parser, the
# web shell off, MCP off, auto-migrate on, any SQLite mount, replicas other
# than 1, and a DATABASE_URL or SESSION_SECRET in plain text.
(.properties.template.containers | length) == 1
and ((.properties.template.volumes // []) | length) == 0
and ((.properties.template.containers[0].volumeMounts // []) | length) == 0
and .properties.template.scale.minReplicas == 1
and .properties.template.scale.maxReplicas == 1
and ((.properties.template.containers[0].env
      | map({(.name): (if (.value // "") != "" then .value else ("secretRef:" + (.secretRef // "")) end)})
      | add) as $e
  | $e.ONDA_DB_BACKEND == "postgres"
    and $e.ONDA_PG_MAX_OPEN_CONNS == "5"
    and $e.EXECUTION_ENABLED == "false"
    and $e.EXECUTION_MODE == "paper"
    and $e.AGENT_MODE == "parser"
    and $e.SERVE_WEB == "true"
    and $e.MCP_ENABLED == "true"
    and (($e.ONDA_DB_AUTO_MIGRATE // "false") == "false")
    and (($e.DATABASE_URL // "") | test("^secretRef:.+"))
    and (($e.SESSION_SECRET // "") | test("^secretRef:.+")))
