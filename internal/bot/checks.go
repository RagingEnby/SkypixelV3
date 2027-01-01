package bot

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
)

// CheckReason says why a command check failed. Python used one exception
// class for each reason.
type CheckReason int

const (
	// CheckFailed is disnake's plain CheckFailure.
	CheckFailed CheckReason = iota
	// DevServerUnavailable means the patron role could not be checked.
	DevServerUnavailable
	// UserNotInDevServer means the user is not in the dev server.
	UserNotInDevServer
	// UserNotAPatron means the user lacks the patron role.
	UserNotAPatron
)

// CheckFailure is a failed command check. Command error hooks get it, so
// they can show the matching error embed.
type CheckFailure struct {
	Reason  CheckReason
	Message string
	// Err is the error that caused the failure, if any.
	Err error
}

func (e *CheckFailure) Error() string { return e.Message }

func (e *CheckFailure) Unwrap() error { return e.Err }

// CheckFunc is a check that runs before every application command. It
// returns a *CheckFailure to block the command. Any other error is logged as
// a failed event, as in disnake.
type CheckFunc func(ctx context.Context, inter *Interaction) error

// PatronCheck lets a user-installed command run only for patrons in the dev
// server. A command used through a server install needs no patron role. It
// is the port of checks.patron_only_check.
func PatronCheck(ctx context.Context, inter *Interaction) error {
	return patronCheck(ctx, inter.bot.Session, inter.Interaction)
}

func patronCheck(ctx context.Context, session *discordgo.Session, inter *discordgo.Interaction) error {
	owners := inter.AuthorizingIntegrationOwners
	if _, ok := owners[discordgo.ApplicationIntegrationUserInstall]; !ok {
		return nil
	}
	// A command installed both ways carries both keys. The server's install
	// authorizes it without a patron role. A guild id of 0 means the bot's
	// DMs.
	if guildID, ok := owners[discordgo.ApplicationIntegrationGuildInstall]; ok && parseID(guildID) != 0 {
		return nil
	}
	devServer := strconv.FormatInt(constants.DevServerID, 10)
	if _, err := session.State.Guild(devServer); err != nil {
		return &CheckFailure{Reason: DevServerUnavailable, Message: "The dev server is unavailable."}
	}
	userID := ""
	if inter.Member != nil && inter.Member.User != nil {
		userID = inter.Member.User.ID
	} else if inter.User != nil {
		userID = inter.User.ID
	}
	member, err := session.State.Member(devServer, userID)
	if err == nil {
		// Member returns a pointer that gateway updates overwrite in place.
		// Keep the role check under the read lock, but never hold it over REST.
		session.State.RLock()
		defer session.State.RUnlock()
	} else {
		member, err = session.GuildMember(devServer, userID, discordgo.WithContext(ctx))
		var restErr *discordgo.RESTError
		switch {
		case err == nil:
		case errors.As(err, &restErr) && restErr.Response != nil && restErr.Response.StatusCode == http.StatusNotFound:
			member = nil
		case errors.As(err, &restErr):
			return &CheckFailure{
				Reason:  DevServerUnavailable,
				Message: "Cannot check the patron role in the dev server.",
				Err:     err,
			}
		default:
			return err
		}
	}
	if member == nil {
		return &CheckFailure{Reason: UserNotInDevServer, Message: "Join the dev server to use this command."}
	}
	if !slices.Contains(member.Roles, strconv.FormatInt(constants.PatronRole, 10)) {
		return &CheckFailure{Reason: UserNotAPatron, Message: "This command requires the patron role."}
	}
	return nil
}

// IsOwner reports whether the user is the bot's owner.
func IsOwner(userID int64) bool { return userID == constants.OwnerID }
