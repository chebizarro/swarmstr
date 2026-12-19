// Package builtin registers the channel constructors shared by the daemon and CLI.
package builtin

import (
	_ "metiq/internal/extensions/bluebubbles"
	_ "metiq/internal/extensions/discord"
	_ "metiq/internal/extensions/email"
	_ "metiq/internal/extensions/feishu"
	_ "metiq/internal/extensions/googlechat"
	_ "metiq/internal/extensions/imessage"
	_ "metiq/internal/extensions/irc"
	_ "metiq/internal/extensions/line"
	_ "metiq/internal/extensions/matrix"
	_ "metiq/internal/extensions/mattermost"
	_ "metiq/internal/extensions/msteams"
	_ "metiq/internal/extensions/nextcloud"
	_ "metiq/internal/extensions/qqbot"
	_ "metiq/internal/extensions/signal"
	_ "metiq/internal/extensions/slack"
	_ "metiq/internal/extensions/sms"
	_ "metiq/internal/extensions/synology"
	_ "metiq/internal/extensions/telegram"
	_ "metiq/internal/extensions/twitch"
	_ "metiq/internal/extensions/whatsapp"
	_ "metiq/internal/extensions/whatsappweb"
	_ "metiq/internal/extensions/zalo"
	_ "metiq/internal/extensions/zalouser"
)
