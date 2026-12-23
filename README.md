# What is Skypixel
Skypixel is a Discord bot I have worked on and off on for a couple years now. It's made to assist with item collecting in Hypixel SkyBlock.

Originally, Skypixel was made as a frontend to search through spreadsheets from [iTEM](https://tem.cx/) in the same style as [TEMBot](https://discord.com/users/937105508320546896)'s `/spook-search` command. However, over time it evolved into much more.

# Configuration
The bot reads its settings from environment variables. On startup it also loads a `.env` file from the working directory, if one exists. Copy `.env.example` to `.env`, fill it in, and run `chmod 600 .env`. Git ignores `.env`. Variables already set in the shell take priority over the file.
- `SKYPIXEL_BOT_TOKEN` and `SKYPIXEL_MONGODB_URI` are required.
- `SKYPIXEL_STORAGE_DIR` is the data folder. The default is `storage`.
- `SKYPIXEL_API_URL` is the RagingEnby API. The default is `http://127.0.0.1:8001`, which skips Cloudflare when the bot runs on the same host as the API.

To pause Discord output, create an empty file named `muted` in the storage folder. Tracker alerts wait in the outbox and go out after you delete the file. Other messages, such as guild join logs, are skipped while the file exists.

# Running it
Skypixel needs [uv](https://docs.astral.sh/uv/), a Discord bot token, and a MongoDB database.

1. Fill in `.env` as described above.
2. Run `uv run main.py`.

The bot keeps its state and logs in `storage/`.

The other channel and role IDs in `skypixel/constants.py` belong to the live bot's servers. Change them before you run your own copy.

`config/subscriptions.toml` lists the channels that receive each alert and the ping sent with it. Edit it and restart the bot to add or remove a subscriber. Set `SKYPIXEL_SUBSCRIPTIONS` to read the list from another file. The bot refuses to start if an entry is malformed, and logs a warning at startup for each listed channel it cannot find or post embeds in.

# Checks
```sh
uv run ruff check .
uv run ruff format --check .
uv run pyright
uv run python -W error::ResourceWarning -m unittest discover -s tests -t .
```

# The Go port
`cmd/skypixel` and `internal/` hold a Go port of the bot. It needs Go 1.26.8 or newer.

The Go bot’s owner-only `Execute` command accepts five actions in the dev server. Send `help`, `tracker-state <name>`, `reload-catalog`, `runtime`, or `servers` in a message and use `Execute` on it. Go does not run Python code. Replies are private to the caller. The original message and the bot’s reaction remain visible in the channel. `reload-catalog` can rewrite the cached `items.json`.

Build it from the repo root:
```sh
go build -o bin/skypixel ./cmd/skypixel
```
Do not use `-o skypixel`. The `skypixel/` Python folder already has that name, so Go would put the binary inside it.

Run `bin/skypixel` from the repo root. It reads the same `.env` file and the same variables as the Python bot: `SKYPIXEL_BOT_TOKEN`, `SKYPIXEL_MONGODB_URI`, `SKYPIXEL_STORAGE_DIR`, `SKYPIXEL_API_URL`, and `SKYPIXEL_SUBSCRIPTIONS`. The `muted` file works the same way.

The Go port reads and writes the same storage folder as the Python bot, including `skypixel.db`, `items.json`, and the logs. Only one bot can use a storage folder at a time. Both bots lock `skypixel.lock` in the storage folder at startup, so a second bot, Go or Python, exits with an error while the first still runs. Stop one before you start the other.

The Go bot saves active and ended auction uploads in SQLite files under `storage/upload-spool/` before advancing the scan cursors. If MongoDB is down, the files grow until uploads resume. Include this folder in storage backups. The Go bot retries pending uploads after a restart. The Python bot on this branch leaves them untouched.

Alerts for auctions, but not for BINs, have a Current Bid field that the Go bot edits as bids come in. It shows the highest bid, who made it, and when. It keeps the highest bids and the message IDs in `skypixel.db`, in two tables that the Python bot ignores. Bids come from the pages each scan reads. If those pages do not cover every change since the last check, the bot reads more pages and stops a second before the next scan is due. After a restart it reads until it has found every auction it follows, except those that ended over ten minutes ago. It forgets an auction an hour after the auction ends, or a week after if an edit still fails, for example in an archived thread. It forgets nothing while an alert waits to be sent. If an auction ends while the bot is down for more than a minute, its alert keeps the last bid the bot saw, because the API no longer lists the auction.

Each scan also looks a minute further back than the last snapshot, because the API lists many new auctions a snapshot late. It takes only auctions that it has not handled yet. The Python bot skips these. The first scan after a restart does too.

Checks:
```sh
gofmt -l .
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go test -race -count=1 ./...
```
`gofmt -l .` should print nothing.

# History
- SkypixelV1 was HORRIBLY coded with abysmal performance, near constant crashes, and a level beyond spaghetti code.
- SkypixelV2 was never finished as I lost interest before finishing it. Then, upon coming back to it, I realized just how bad the code was again!
- SkypixelV3 is, hopefully, the final full recode of Skypixel made to fix all of these problems.

# Future
- Implement a mineflayer bot to monitor when alpha opens/closes and when the kick message changes
- Eventually, I will make SkypixelV4 which will be done fully in GOLANG.

# Thanks to...
- [iTEM](https://tem.cx/) for supplying much of the data used for the item database module of Skypixel and its owner [TGWaffles](https://github.com/TGWaffles/) for creating it
- [artificialair](https://github.com/artificialair/) for helping me a LOT in the __EARLY__ days of Skypixel when I was just getting back into development and was very bad at it
- [Antisniper](https://api.antisniper.net/) for supplying the initial rank tracker data
- [matdev](https://matdoes.dev/) for supplying a [VERY large Minecraft player database](https://matdoes.dev/minecraft-uuids) used in the bots backend
- [Hypixel](https://api.hypixel.net/) for making this project possible

# License
Skypixel is licensed under the [GNU Affero General Public License v3.0](LICENSE). You may change and sell the code, but anything you build from it, including a hosted copy of the bot, must be released under the same license with its source.
