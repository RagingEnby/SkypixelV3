package rankviews

import (
	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// The option descriptions are the Python docstring parameter lines, which
// disnake sent as descriptions.

func playerOption() *discordgo.ApplicationCommandOption {
	return &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionString,
		Name:        "player",
		Description: "A Minecraft username or UUID",
		Required:    true,
	}
}

func subcommand(name, description string, options ...*discordgo.ApplicationCommandOption) *discordgo.ApplicationCommandOption {
	return &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionSubCommand,
		Name:        name,
		Description: description,
		Options:     options,
	}
}

// Definition returns /ranks as disnake registered it: installable in servers
// and for users, usable in servers, bot DMs, and private channels.
func Definition() *discordgo.ApplicationCommand {
	rank := &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionString,
		Name:        "rank",
		Description: "The rank to list",
		Required:    true,
	}
	for _, special := range types.SpecialRanks() {
		rank.Choices = append(rank.Choices, &discordgo.ApplicationCommandOptionChoice{
			Name:  string(special),
			Value: string(special),
		})
	}
	query := &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionString,
		Name:        "query",
		Description: "Page number or part of a username to filter by",
	}
	return &discordgo.ApplicationCommand{
		Type:        discordgo.ChatApplicationCommand,
		Name:        "ranks",
		Description: "Various utilities relating to Special Hypixel ranks!",
		IntegrationTypes: &[]discordgo.ApplicationIntegrationType{
			discordgo.ApplicationIntegrationGuildInstall,
			discordgo.ApplicationIntegrationUserInstall,
		},
		Contexts: &[]discordgo.InteractionContextType{
			discordgo.InteractionContextGuild,
			discordgo.InteractionContextBotDM,
			discordgo.InteractionContextPrivateChannel,
		},
		Options: []*discordgo.ApplicationCommandOption{
			subcommand("update", "Update a player's rank in my database", playerOption()),
			subcommand("watch", "Check a player for rank changes more often", playerOption()),
			subcommand("unwatch", "Remove a player you added from the watchlist", playerOption()),
			subcommand("watchlist", "Show the watched players"),
			subcommand("counts", "Get the number of players with each rank"),
			subcommand("list", "Get a list of players with a specific rank", rank, query),
		},
	}
}
