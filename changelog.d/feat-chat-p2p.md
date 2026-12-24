- Added `hap chat` between machines that share a remote database (`database.engine` libsql; turso is untried): messages
  go straight from machine to machine, encrypted, and `hap status` shows who is connected
- Added `chat.offline_hold_days` (default 7): a message for a machine that is away also waits in the shared
  database that long; 0 keeps message text out of the database
- With a shared database, turning chat on now makes this machine contact others: its addresses go to that
  database, a STUN server (Cloudflare's by default) sees its public address, and undelivered messages wait in the
  database as readable text. The command that turns it on says so; a machine that already had chat on starts
  doing it after the update. `chat.stun_urls none` and `chat.offline_hold_days 0` turn those two off
- Added `chat.stun_urls` and `chat.turn_url`, `chat.turn_username`, `chat.turn_password` for machines behind NAT.
  The relay settings are refused, with the steps to take, until a shared database is set up
