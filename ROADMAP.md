# Cleanup roadmap

This follows the audit of `main` at 89ac1b1, which found 23 bugs and 188 separate removals. Work is on the `chore/slop-cleanup` branch. Nothing here has been deployed.

Each step ends with the full checks from the README passing.

## 1. Bugs
- [x] Missed auctions: look back 60 seconds and remember what was handled
- [x] Paging stops early after a long gap
- [x] Soul search skips a soul after a failed page load
- [x] A bad item list answer is logged without the reason
- [x] The README does not mention the Server Members Intent
- [ ] `.gitignore` hides `skypixel/storage/` from ruff, git and built packages
- [ ] An older auction copy can overwrite a newer one after a full disk
- [ ] A full disk is reported as "cannot rollback"
- [ ] An alert held for over 6 hours gets only one send attempt
- [ ] Uploads from memory have no limit on a stuck DNS lookup
- [ ] Tests that hang or leave a server running instead of failing

## 2. Cleanup, low and medium risk
- [ ] Clients, domain and their tests
- [ ] Commands, delivery, formatting and their tests
- [ ] Rank tracker, status and their tests
- [ ] Other trackers and their tests
- [ ] Storage, uploads, startup and their tests
- [ ] Test-only leftovers that cross files

## 3. Cleanup, high risk
One commit each, so any of them can be reverted alone.

## 4. Final check
- [ ] All removals together: full checks, a built package, a start and stop with no Discord login, a live auction scan
- [ ] Fresh review of the whole diff

## Needs approval first
These change what Discord users see.

## Not doing
- One slow channel delays new alerts for other channels: no real case in a week of data, and the fix adds more code than it saves.
- A document over 16 MB blocks uploads: the real ones are a few KB.
- A hung auction request also delays the ended-auction scan: seen once in 12 days.
- A server that kicks the bot costs 30 retries per alert: has not happened, and the log already says so.
- A rate-limited channel rename delays the next rank check: has not happened, and nothing is lost.
