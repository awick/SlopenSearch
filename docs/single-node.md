# Single-node deployment

Both binaries accept the same HTTPS and Basic Auth environment variables.

| Variable | Value |
|---|---|
| `SLOP_TLS_CERT_FILE` | PEM server certificate followed by any intermediate certificates. |
| `SLOP_TLS_KEY_FILE` | PEM private key for the server certificate. |
| `SLOP_TLS_CLIENT_CA_FILE` | Optional PEM CA bundle. When set, clients must present a certificate signed by a trusted CA. |
| `SLOP_AUTH_FILE` | Optional JSON users and roles file. Setting this requires HTTPS. |

Configure the certificate and key together. The server uses TLS 1.2 or later.
Point client trust configuration at the CA that signed the server certificate and
connect using a hostname or IP in the certificate's subject alternative names.

## Users and roles

Create the auth file using the following example. It prompts for an admin password
and stores a salted PBKDF2-HMAC-SHA256 hash with 600,000 iterations. Keep the file
readable only by the account running SlopenSearch.

```sh
umask 077
python3 - <<'PY'
import getpass
import hashlib
import json
import secrets

salt = secrets.token_bytes(16)
password = getpass.getpass("Admin password: ").encode()
key = hashlib.pbkdf2_hmac("sha256", password, salt, 600_000)
with open("users.json", "x") as file:
    json.dump({"users": {"admin": {
        "salt": salt.hex(), "hash": key.hex(), "roles": ["all_access"]
    }}}, file, indent=2)
PY
```

`all_access` grants all API access. Define narrower roles in the top-level `roles`
object and list their names in each user's `roles` array. For example, the role
below grants access to the root endpoint, cluster health and stats, node info and
stats, and individual documents under names matching `logs-*`.

```json
{
  "support": {
    "cluster_monitor": true,
    "read_documents": ["logs-*"]
  }
}
```

The `read_documents` permission covers `GET` and `HEAD` on one named index or
alias via `_doc` and `_source`. If you grant access to an alias, its backing
index is reachable through that alias. Put only intended targets behind aliases
that match a grant. It also covers documents fetched by terms or shape lookups
during a search.

| Permission | Scope |
|---|---|
| `search_indices` | `_search`, `_msearch`, PIT create/search/delete, scroll start/continue/clear, `_search/template`, `_msearch/template` and `_render/template`. Each concrete index resolved from the request (or stored in a PIT/scroll context) must match a pattern. Wrapper and percolate queries enforce the user's lookup permissions during evaluation. A forbidden `_msearch` or `_msearch/template` item returns its own error. |
| `write_documents` | Index, create, update and delete documents in existing indices. The concrete write index and any destination set by an ingest pipeline must match a pattern. Combined with `search_indices`, also authorizes `_delete_by_query` and `_update_by_query` on matching indices. |
| `bulk_indices` | `_bulk` on matching indices. Each item also needs its own `write_documents` grant. A forbidden item returns its own error. |

Roles can combine these permissions. For example, `{"search_indices":["logs-*"],"write_documents":["logs-ingest-*"],"bulk_indices":["logs-ingest-*"]}`
allows log searches and ingestion into existing `logs-ingest-*` indices.
Index creation and administrative APIs require `all_access`. User and role
changes take effect at the next restart.

Query `GET /_plugins/_security/authinfo` to see the authenticated user,
assigned roles, `backend_roles`, `custom_attribute_names`, `tenants`, and
`user_requested_tenant` (from the `securitytenant` header). Missing or invalid
credentials return `401` with the Basic Auth challenge. An authenticated
request outside the user's grants returns `403 security_exception`.

## Offline backup and restore

1. Stop the server cleanly so it flushes pending writes. Copy the entire configured
   `SLOP_DATA_DIR`, including the snapshot and every journal file, to the backup
   location. Restart the original server after the copy finishes.
2. To restore, copy the backup into an empty directory and give the server account
   read and write access. Start a separate instance of the same implementation
   and version using that directory as `SLOP_DATA_DIR`. Use a different port when
   keeping the original instance running.
3. Check cluster health, index mappings, aliases, document counts and a sample of
   document contents before directing clients to the restored instance.

TLS and user configuration live outside the data directory when configured as
separate files. Preserve them separately and protect copies of private keys and
password hashes.

## Journal errors

A journal write, sync or compaction error causes write requests to return
`503 io_exception` until the server restarts. Background write tasks report the
error in their task result. The server logs the underlying I/O error.

Resolve the storage error before restarting. A request that was in progress
when the error occurred has an uncertain outcome. Reads may reflect those
changes in memory until restart. Check the recovered state before retrying
operations that can apply changes more than once.
