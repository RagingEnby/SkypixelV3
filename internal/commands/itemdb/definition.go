package itemdb

import (
	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// The option descriptions are the Python docstring parameter lines, which
// disnake sent as descriptions.

func stringOpt(name, description string) *discordgo.ApplicationCommandOption {
	return &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionString,
		Name:        name,
		Description: description,
	}
}

func intOpt(name, description string) *discordgo.ApplicationCommandOption {
	return &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionInteger,
		Name:        name,
		Description: description,
	}
}

// rankOpt is a PrefixRank option, which disnake turned into a choice list.
func rankOpt(name, description string) *discordgo.ApplicationCommandOption {
	option := stringOpt(name, description)
	for _, rank := range types.PrefixRanks() {
		option.Choices = append(option.Choices, &discordgo.ApplicationCommandOptionChoice{
			Name:  string(rank),
			Value: string(rank),
		})
	}
	return option
}

func subcommand(name, description string, options ...*discordgo.ApplicationCommandOption) *discordgo.ApplicationCommandOption {
	return &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionSubCommand,
		Name:        name,
		Description: description,
		Options:     options,
	}
}

// giftOptions are the options of gift_query searches.
func giftOptions() []*discordgo.ApplicationCommandOption {
	return []*discordgo.ApplicationCommandOption{
		intOpt("edition", "Edition number"),
		rankOpt("sender_rank", "Rank of the sender"),
		stringOpt("sender_name", "Name of the sender"),
		rankOpt("recipient_rank", "Rank of the recipient"),
		stringOpt("recipient_name", "Name of the recipient"),
	}
}

// Definition returns /itemdb as disnake registered it: installable in
// servers and for users, usable in servers, bot DMs, and private channels.
func Definition() *discordgo.ApplicationCommand {
	query := stringOpt("query", "A JSON query or an item UUID")
	query.Required = true
	memento := stringOpt("memento", "The memento to search for")
	memento.Autocomplete = true
	return &discordgo.ApplicationCommand{
		Type:        discordgo.ChatApplicationCommand,
		Name:        "itemdb",
		Description: "Commands that use the RagingEnby item database",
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
			subcommand("search", "Owner only. Search the item database with a JSON query", query),
			subcommand("soul-search", "Count the Cake Souls that match a captured player, a capturer, or a cake owner",
				rankOpt("captured_rank", "Rank of the captured player"),
				stringOpt("captured_player", "Name of the captured player"),
				rankOpt("captured_by_rank", "Rank of the player who captured the soul"),
				stringOpt("captured_by_name", "Name of the player who captured the soul"),
				rankOpt("cake_owner_rank", "Rank of the cake's owner"),
				stringOpt("cake_owner_name", "Name of the cake's owner"),
			),
			subcommand("clay-search", "Search the itemdb for a Builder's Clay", giftOptions()...),
			subcommand("basket-search", "Search the itemdb for a Basket of Hope",
				intOpt("edition", "Edition number"),
				rankOpt("basket_player_rank", "Rank of the basket's player"),
				stringOpt("basket_player_name", "Name of the basket's player"),
			),
			subcommand("elevator-search", "Search the itemdb for an Ancient Elevator", giftOptions()...),
			subcommand("memento-search", "Search the itemdb for a Memento",
				memento,
				intOpt("edition", "Edition number"),
				rankOpt("recipient_rank", "Rank of the recipient"),
				stringOpt("recipient_name", "Name of the recipient"),
				stringOpt("recipient_id", "UUID of the recipient"),
			),
			subcommand("racinghelm-search", "Search the itemdb for a Racing Helmet",
				intOpt("auction", "Auction number"),
				intOpt("bid", "Bid number"),
				intOpt("price", "Winning price in coins"),
				rankOpt("buyer_rank", "Rank of the buyer"),
				stringOpt("buyer_name", "Name of the buyer"),
			),
			subcommand("spacehelm-search", "Search the itemdb for a (Dctr) Space Helmet", giftOptions()...),
		},
	}
}
