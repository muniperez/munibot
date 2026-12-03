package discord

import "github.com/bwmarrin/discordgo"

// noMentions suppresses every mention type, so bot output never pings users
// or roles.
func noMentions() *discordgo.MessageAllowedMentions {
	return &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
}
