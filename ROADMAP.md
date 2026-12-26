# Cleanup roadmap

This follows the audit of `main` at 89ac1b1, which found 23 bugs and 188 separate removals. Work is on the `chore/slop-cleanup` branch. Nothing here has been deployed.

Each step ends with the full checks from the README passing.

## 1. Bugs
- [x] Missed auctions: look back 60 seconds and remember what was handled
- [x] Paging stops early after a long gap
- [x] Soul search skips a soul after a failed page load
- [x] A bad item list answer is logged without the reason
- [x] The README does not mention the Server Members Intent
- [x] `.gitignore` hides `skypixel/storage/` from ruff, git and built packages
- [x] An older auction copy can overwrite a newer one after a full disk
- [x] A full disk is reported as "cannot rollback"
- [x] An alert held for over 6 hours gets only one send attempt
- [x] Uploads from memory have no limit on a stuck DNS lookup
- [x] Tests that hang or leave a server running instead of failing

## 2. Cleanup, low and medium risk
- [x] Clients, domain and their tests
- [x] Commands, delivery, formatting and their tests
- [x] Rank tracker, status and their tests
- [x] Other trackers and their tests
- [x] Storage, uploads, startup and their tests
- [x] Test-only leftovers that cross files

## 3. Cleanup, high risk
One commit each. All of them revert cleanly on their own except 4c17c18, which later commits build on.
- [x] 416009c: the one-time JSON import. A copy older than the move to SQLite must run an older version once first
- [x] 4c17c18: the counted MongoDB client registry. A malformed address now stops the start
- [x] 7966257: the second way to pass embeds to `broadcast()`
- [x] cfbb6fa: the closable cog protocol
- [x] 00790f2: the second "first on_ready" marker
- [x] 241b440: repeated close guards
- [x] 36fdd4b: the separate thread lookup

## 4. Final check
- [x] All removals together: full checks, a built package, a start and stop with no Discord login, a live auction scan
- [x] Fresh review of the whole diff

## Changes that needed approval
These change what Discord users see. Red approved them on 2026-12-25.
- [x] Fallen Star Boots and Leggings are listed as chestplates in color alerts
- [x] A failed View Lore click never answers
- [x] `/itemdb memento-search` finds two of the five Cake Slices of the Century by name
- [x] "Q&A" loses "&A" in MOTD and lore text
- [x] New zones are listed in random order
- [x] The DM notice is sent while the bot is muted
- [x] Starred Reaper armor in its normal red counts as exotic

## Not doing
- A repeat fire sale replaces the earlier record in MongoDB. Red decided to leave it.
- Three removals that change visible output, about 64 lines: the second username lookup in POI alerts, the rank list in the status bot, and the copied Starred Adaptive colors. Red decided to leave them.
- An auction with no start or update time counts as time 0 and is skipped. Raising an error instead would let one bad row stop all auction alerts.
- The closed checks in `UploadQueue` stay. They guard against losing records without a trace.
- Four small removals (`clients-6`, `clients-10`, `ranktracker-7`, `auctionhouse-4`): another change replaced them or they made the code worse.
- A watched player who changes their name leaves the watchlist: the watchlist is unused, and the Go version does not have it.
- One slow channel delays new alerts for other channels: no real case in a week of data, and the fix adds more code than it saves.
- A document over 16 MB blocks uploads: the real ones are a few KB.
- A hung auction request also delays the ended-auction scan: seen once in 12 days.
- A server that kicks the bot costs 30 retries per alert: has not happened, and the log already says so.
- A rate-limited channel rename delays the next rank check: has not happened, and nothing is lost.
