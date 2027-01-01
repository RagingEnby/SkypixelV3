# Local discordgo patch

This is the runtime package from github.com/bwmarrin/discordgo v0.29.0,
formatted with Go 1.26. The root module pins the replacement to this version.

Only wsapi.go has code changes. OpenWithOptions lets the bot cancel gateway
discovery. During Open, the session lock is already held. A reconnect frame
returns an error so Open closes the socket and the bot retries. A heartbeat
acknowledgement updates the timestamp under the existing lock.

When upstream supports cancellable discovery and fixes both lock paths,
remove the replacement and this directory, update the Open call in
internal/bot/gateway.go and run `go test -race ./internal/bot`.
