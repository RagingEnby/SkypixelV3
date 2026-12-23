// Package constants holds the fixed IDs, URLs, and tables the bot uses.
// discord.go has the Discord IDs and credit text from the top of
// skypixel/constants.py. items.go has the item tables.
package constants

// OwnerPFP is the icon shown next to the credit footer.
const OwnerPFP string = "https://github.com/RagingEnby/SkypixelRepo/blob/main/pfp.png?raw=true"

// DiscordInvite is the dev server invite.
const DiscordInvite string = "https://discord.gg/uSQx2rWHu2"

// CreditFooters is the footer text that embeds.AddFooter picks from. Python
// kept a set and picked from sorted(CREDIT_FOOTERS), so this list is in that
// sorted order.
var CreditFooters = [...]string{
	"Join my server! discord.gg/uSQx2rWHu2",
	"Made by @ragingenby",
	"Support me on Patreon! patreon.com/RagingEnby",
}

// Discord IDs of the owner, the dev server, its roles, and its channels.
const (
	OwnerID                     int64 = 447861538095759365
	DevServerID                 int64 = 1066589212348006401
	JoinLogChannel              int64 = 1340389033951629525
	ErrorLogChannel             int64 = 1131089040733634560
	InviteLogChannel            int64 = 1150164916578299945
	CommandLogChannel           int64 = 1111050267975221326
	DMLogChannel                int64 = 1173328319320698941
	PatronRole                  int64 = 1198471307013132379
	AdminSpawnedItemsChannel    int64 = 1359366355819823334
	OGReforgesChannel           int64 = 1359367040091295854
	SemiOGReforgesChannel       int64 = 1359367058009358536
	POIAuctionsChannel          int64 = 1359374618946699504
	OldItemAuctionsChannel      int64 = 1359377036111511732
	SeymourAuctionsChannel      int64 = 1360000687668334792
	ExoticAuctionsChannel       int64 = 1362226845696917555
	EditionedAuctionsChannel    int64 = 1366804475628486757
	CakeSoulAuctionsChannel     int64 = 1365795200235999413
	CheapRedSoulRole            int64 = 1366215277834014721
	CheapSoulRole               int64 = 1366217072346136688
	ExoticAuctionsThreadsParent int64 = 1425548644362354859
	// SeymourTwinRole is pinged when a listed Seymour piece shares its exact
	// hex with another piece. 0 sends the alert without a ping.
	SeymourTwinRole int64 = 0
)
