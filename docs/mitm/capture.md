# Inspect MITM and adapter captures

Each recorded exchange creates one row in `requests`
and stores its raw request and response bytes in `bodies`, keyed by
`request_row_id`. Provider decoders can also create decoded representations and
tool events.

`bodies` is a view. Most requests repeat the earlier messages of a conversation.
Clyde stores each different piece of a body once in an hour file, and the view
returns the original bytes.

## Record a single listener

1. Run `clyde listen mitm` for a proxy or `clyde listen adapter` for an API
   endpoint. To compare both, run each command in a separate terminal.
   Each command picks a free local port and prints its address and private
   SQLite database path. Use `--port` to choose a specific port.
2. Point the client at the printed address. For a proxy, set the client's
   HTTPS proxy address. For an OpenAI client, append `/v1` to the address
   and use it as the API base URL.
3. Reproduce the problem. Clyde prints each saved exchange with its row ID.
   Open the printed database in SQLite and run this query to inspect recent requests.

   ```sql
   SELECT id, client, method, host, path, status, duration_ms
   FROM requests ORDER BY id DESC LIMIT 20;
   ```

4. Press Ctrl-C to stop the listener. Clyde deletes the private directory on
   exit unless the command included `--keep`. Captures can contain private
   headers and conversation content.

To reuse a configured listener on a new port, supply its name, for example
`clyde listen mitm cli.codex` or `clyde listen adapter gemini`. A named adapter
uses its configured login restrictions and response format. Use
`clyde listen adapter --cursor` for an unnamed Cursor listener.

The proxy skips hooks that edit traffic unless the command includes `--hooks`.
The adapter records both client and provider exchanges. Each command records
until it stops, regardless of the daemon's recording deadline.

## Record daemon traffic

Enable a temporary recording period through the [capture settings](../logging/config.md)
before reproducing a problem.

## Select exchange metadata

Use these fields to filter recorded exchanges:

- `client` identifies the listener, such as `app.cursor`, or the adapter egress client.
- `host` identifies the destination domain.
- `provider` identifies the registered provider, or `unspecified` when a provider does not claim the host.
- `concern` groups exchanges by request classification.

During a recording period, a listener records exchanges for every host it
intercepts. Provider classification assigns metadata rather than selecting
which exchanges to record.

## Search body bytes

Scan raw body bytes with a hex match joined from `bodies` to `requests`:

```sql
SELECT r.id, r.client, r.provider, r.host, r.path, r.status, b.which
FROM bodies b
JOIN requests r ON r.id = b.request_row_id
WHERE instr(hex(b.data), hex('YOUR_PHRASE')) > 0
ORDER BY r.ts DESC;
```

Use `instr(hex(b.data), hex('YOUR_PHRASE'))` for binary bodies. SQLite text
conversion stops at the first NUL byte. The hex match scans the whole blob.

Start without a `client`, `provider`, or `host` filter. Add those filters after
the raw scan identifies matching exchanges.

Keep query output that contains private content out of tickets and chat.
