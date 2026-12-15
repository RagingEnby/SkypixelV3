package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/status"
)

// presence is the status tracker's view of the bot. It is the port of the
// bot.ws, bot.guilds, and bot.change_presence calls in trackers/status.py.
type presence struct{ bot *bot.Bot }

// GatewayOpen reports whether the gateway connection is up, as Python
// checked that bot.ws was set and open. discordgo clears DataReady when the
// socket closes and sets it again once the new connection sends heartbeats.
func (p presence) GatewayOpen() bool {
	session := p.bot.Session
	session.RLock()
	defer session.RUnlock()
	return session.DataReady
}

// SetCustomStatus sets the custom status. An error from a socket that closed
// during the update wraps status.ErrGatewayClosed, as Python caught
// ConnectionResetError and disnake.ConnectionClosed.
func (p presence) SetCustomStatus(ctx context.Context, text string) error {
	err := p.bot.SetActivity(ctx, text)
	if gatewayClosed(err) {
		return fmt.Errorf("%w: %w", status.ErrGatewayClosed, err)
	}
	return err
}

// GuildCount is len(bot.guilds).
func (p presence) GuildCount() int {
	state := p.bot.Session.State
	state.RLock()
	defer state.RUnlock()
	return len(state.Guilds)
}

// gatewayClosed reports whether err means the gateway socket is gone: no
// socket between connections, a close frame already sent or received, or a
// connection the network closed or reset.
func gatewayClosed(err error) bool {
	if err == nil {
		return false
	}
	var closeErr *websocket.CloseError
	return errors.Is(err, discordgo.ErrWSNotFound) ||
		errors.Is(err, websocket.ErrCloseSent) ||
		errors.As(err, &closeErr) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}
