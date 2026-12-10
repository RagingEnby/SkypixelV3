// Package deps pins modules that later rewrite slices import, so go mod tidy
// keeps them while those packages are still being written. Delete it once
// every listed module has a real importer.
package deps

import (
	_ "github.com/BurntSushi/toml"
	_ "github.com/bwmarrin/discordgo"
	_ "go.mongodb.org/mongo-driver/v2/mongo"
	_ "golang.org/x/sync/singleflight"
	_ "modernc.org/sqlite"
)
