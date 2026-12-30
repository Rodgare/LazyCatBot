package discord

import (
	"LazyCatBot/internal/sirus"
	"LazyCatBot/internal/storage"
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

type BotHandler struct {
	sirusClient    *sirus.Client
	LbStore        *storage.LeaderboardStorage
	SubStore       *storage.SubscribeStorage
	PlayerSubStore *storage.PlayerSubscribeStorage
	GMStore        *storage.GuildMembersStorage
	arStore        *storage.ActualRaidsStorage
	MythicStore    *storage.MythicLeaderboardStorage
	Logger         *slog.Logger
	AdminUserID    string
	ResyncFunc     func(realm string, force bool)
	PremiumStore   *storage.PremiumStore
	PremiumPricing PremiumPricing
	PremiumURL     string
	FreeGuildLimit int
	KillHistory    *storage.KillHistoryStorage
	CharacterCache *storage.CharacterCacheStorage
	Reporter       *DiscordReporter
	SupportStore   *storage.SupportStorage
	SupportChannel string
}

func NewHandler(
	sc *sirus.Client,
	lb *storage.LeaderboardStorage,
	sub *storage.SubscribeStorage,
	pSub *storage.PlayerSubscribeStorage,
	gm *storage.GuildMembersStorage,
	ar *storage.ActualRaidsStorage,
	mythic *storage.MythicLeaderboardStorage,
	logger *slog.Logger,
) *BotHandler {
	return &BotHandler{
		sirusClient:    sc,
		LbStore:        lb,
		SubStore:       sub,
		PlayerSubStore: pSub,
		GMStore:        gm,
		arStore:        ar,
		MythicStore:    mythic,
		Logger:         logger,
	}
}

func (h *BotHandler) InteractionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if h.Reporter != nil && i.ChannelID != "" && i.GuildID != "" {
		h.Reporter.RememberGuild(i.ChannelID, i.GuildID)
	}
	switch i.Type {
	case discordgo.InteractionApplicationCommand:
		h.HandleSlashCommands(s, i)
	case discordgo.InteractionApplicationCommandAutocomplete:
		h.HandleAutocomplete(s, i)
	case discordgo.InteractionMessageComponent:
		h.HandleButtons(s, i)
	case discordgo.InteractionModalSubmit:
		h.HandleModalSubmit(s, i)
	}
}

// HandleAutocomplete suggests guild players for /profile. Matching is
// case-insensitive and prefix-based, so Cyrillic names work too.
func (h *BotHandler) HandleAutocomplete(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.ApplicationCommandData()
	if data.Name != "profile" || h.KillHistory == nil {
		h.respondAutocomplete(s, i, nil)
		return
	}

	prefix := ""
	for _, opt := range data.Options {
		if opt.Focused {
			prefix = opt.StringValue()
			break
		}
	}

	subs, err := h.SubStore.GetGuildSubsByChannel(i.ChannelID)
	if err != nil || len(subs) == 0 {
		h.respondAutocomplete(s, i, nil)
		return
	}

	since := time.Now().AddDate(0, 0, -28).Unix()
	names, err := h.KillHistory.SearchGuildPlayerNames(subs[0].Realm, subs[0].GuildID, prefix, since, 25)
	if err != nil {
		h.Logger.Error("Profile autocomplete error", "error", err, "guild_id", subs[0].GuildID)
		h.respondAutocomplete(s, i, nil)
		return
	}
	h.respondAutocomplete(s, i, names)
}

func (h *BotHandler) respondAutocomplete(s *discordgo.Session, i *discordgo.InteractionCreate, names []string) {
	choices := make([]*discordgo.ApplicationCommandOptionChoice, 0, len(names))
	for _, name := range names {
		choices = append(choices, &discordgo.ApplicationCommandOptionChoice{
			Name:  name,
			Value: name,
		})
	}
	s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{Choices: choices},
	})
}

func (h *BotHandler) HandleModalSubmit(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.ModalSubmitData()

	if data.CustomID == "support_submit" {
		h.handleSupportSubmit(s, i)
		return
	}

	if data.CustomID == "confirm_remove_channel" {
		if err := h.SubStore.RemoveChannelData(i.ChannelID); err != nil {
			h.Logger.Error("Remove channel data error", "error", err, "channel_id", i.ChannelID)
			s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Content: "❌ Ошибка при удалении канала из отслеживания.",
					Flags:   discordgo.MessageFlagsEphemeral,
				},
			})
			return
		}
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "🗑️ Канал полностью убран из отслеживания: гильдии, игроки и отчёты удалены.",
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	l := h.Logger.With(
		"command_modal", data.CustomID,
		"guild_id", i.GuildID,
		"user", i.Member.User.Username,
	)

	if after, ok := strings.CutPrefix(data.CustomID, "modal_add_player_"); ok {
		realm := after
		playerName := data.Components[0].(*discordgo.ActionsRow).Components[0].(*discordgo.TextInput).Value
		playerName = strings.TrimSpace(playerName)

		id, err := h.sirusClient.FetchPlayerID(realm, playerName)
		if err != nil {
			content := fmt.Sprintf("❌ Не удалось найти персонажа «%s» на сервере %s. Проверьте имя.", playerName, strings.ToUpper(realm))
			if sirus.IsRateLimited(err) {
				content = "⏳ Sirus временно ограничил запросы к API. Попробуйте добавить игрока позже."
			}
			s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Content: content,
					Flags:   discordgo.MessageFlagsEphemeral,
				},
			})
			l.Error("Search character in modal error", "error", err)
			return
		}

		if ok, reason := h.canAddPlayer(i, id, realm); !ok {
			h.freeLimitUpsell(s, i, reason)
			return
		}

		err = h.PlayerSubStore.Subscribe(id, playerName, i.ChannelID, i.GuildID, realm)
		content := fmt.Sprintf("✅ Игрок **%s** (ID: %d) [%s] успешно добавлен!", playerName, id, strings.ToUpper(realm))
		if err != nil {
			content = "❌ Ошибка при добавлении игрока."
			l.Error("Add player in modal window error", "error", err)
		}
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: content,
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	if after, ok := strings.CutPrefix(data.CustomID, "modal_add_guild_"); ok {
		realm := after
		guildIDStr := data.Components[0].(*discordgo.ActionsRow).Components[0].(*discordgo.TextInput).Value
		var guildID int
		fmt.Sscanf(guildIDStr, "%d", &guildID)

		if ok, reason := h.canAddGuild(i, guildID, realm); !ok {
			h.freeLimitUpsell(s, i, reason)
			return
		}

		err := h.SubStore.Subscribe(guildID, i.ChannelID, i.GuildID, realm)
		content := fmt.Sprintf("✅ Гильдия **%d** [%s] успешно добавлена!", guildID, strings.ToUpper(realm))
		if err != nil {
			content = "❌ Ошибка при добавлении гильдии."
			l.Error("Add guild in modal window error", "error", err)
		} else if !h.isPremiumChannel(i) {
			content += "\n\n🐾 Отчёты без очереди и рейтинги за 4 КД — премиум для всего сервера: `/premium`."
		}

		go func(id int, r string) {
			members, guildName, err := h.sirusClient.FetchGuildMembers(r, id)
			if err == nil && members != nil {
				h.GMStore.UpdateGuildMembers(r, id, *members)
				l.Info("Guild members are saved")
				if guildName != "" {
					h.SubStore.SetGuildName(id, r, guildName)
				}
			}
		}(guildID, realm)

		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: content,
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

}

func (h *BotHandler) HandleButtons(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.MessageComponentData()

	if h.HandlePremiumButton(s, i, data.CustomID) {
		return
	}

	if data.CustomID == "premium_open" {
		h.HandlePremiumCommand(s, i)
		return
	}

	if data.CustomID == "open_menu" {
		h.HandleMenuCommand(s, i)
		return
	}

	if data.CustomID == "support_open" {
		h.openSupportModal(s, i)
		return
	}

	switch data.CustomID {
	case "panel_digest":
		h.HandleDigestCommand(s, i)
		return
	case "panel_attendance":
		h.HandleAttendanceCommand(s, i)
		return
	case "panel_top":
		h.HandleTopMCommand(s, i)
		return
	case "panel_topm":
		h.HandleTopMMythicCommand(s, i)
		return
	}

	if strings.HasPrefix(data.CustomID, "range_") {
		h.handleRankingRangeButton(s, i, data.CustomID)
		return
	}

	if strings.HasPrefix(data.CustomID, "select_raid_") {
		if len(data.Values) > 0 {
			selectedValue := data.Values[0]
			if after, ok := strings.CutPrefix(selectedValue, "top_dps_"); ok {
				var raidID, bossID int
				fmt.Sscanf(after, "%d_%d", &raidID, &bossID)
				h.handleRankingRangePrompt(s, i, raidID, bossID, "dps")
				return
			}
			if after, ok := strings.CutPrefix(selectedValue, "top_hps_"); ok {
				var raidID, bossID int
				fmt.Sscanf(after, "%d_%d", &raidID, &bossID)
				h.handleRankingRangePrompt(s, i, raidID, bossID, "hps")
				return
			}
		}
		return
	}

	if after, ok := strings.CutPrefix(data.CustomID, "toggle_reports_"); ok {
		var gID int
		fmt.Sscanf(after, "%d", &gID)
		newState, _ := h.SubStore.ToggleReports(gID, i.ChannelID)
		content := "🔔 Отчеты включены"
		if !newState {
			content = "🔕 Отчеты выключены"
		}
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: content,
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	if data.CustomID == "toggle_mythic_reports" {
		newState, _ := h.SubStore.ToggleMythicReports(i.ChannelID)
		content := "🔔 Мифик-отчёты включены"
		if !newState {
			content = "🔕 Мифик-отчёты выключены"
		}
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: content,
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	if after, ok := strings.CutPrefix(data.CustomID, "remove_player_"); ok {
		playerIDStr := after
		var pID int
		fmt.Sscanf(playerIDStr, "%d", &pID)

		h.PlayerSubStore.Unsubscribe(pID, i.ChannelID, i.GuildID)

		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "✅ Игрок удален из отслеживания.",
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	if after, ok := strings.CutPrefix(data.CustomID, "remove_guild_"); ok {
		guildIDStr := after
		var gID int
		fmt.Sscanf(guildIDStr, "%d", &gID)

		h.SubStore.Unsubscribe(gID, i.ChannelID, i.GuildID)

		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: fmt.Sprintf("✅ Гильдия %d удалена из отслеживания.", gID),
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	if after, ok := strings.CutPrefix(data.CustomID, "top_dps_"); ok {
		var raidID, bossID int
		fmt.Sscanf(after, "%d_%d", &raidID, &bossID)
		h.handleRankingRangePrompt(s, i, raidID, bossID, "dps")
		return
	}

	if after, ok := strings.CutPrefix(data.CustomID, "top_hps_"); ok {
		var raidID, bossID int
		fmt.Sscanf(after, "%d_%d", &raidID, &bossID)
		h.handleRankingRangePrompt(s, i, raidID, bossID, "hps")
		return
	}

	if after, ok := strings.CutPrefix(data.CustomID, "realm_select_guild_"); ok {
		h.handleAddGuildModalWithRealm(s, i, after)
		return
	}

	if after, ok := strings.CutPrefix(data.CustomID, "realm_select_player_"); ok {
		h.handleAddPlayerModalWithRealm(s, i, after)
		return
	}

	switch data.CustomID {
	case "btn_add_player":
		h.handlePromptSelectRealm(s, i, "player")
	case "btn_add_guild":
		h.handlePromptSelectRealm(s, i, "guild")
	}
}

func (h *BotHandler) handlePromptSelectRealm(s *discordgo.Session, i *discordgo.InteractionCreate, targetType string) {
	prefix := fmt.Sprintf("realm_select_%s_", targetType)
	targetName := map[string]string{"guild": "гильдии", "player": "игрока"}[targetType]

	s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: fmt.Sprintf("🌐 **Выберите игровой сервер для добавления %s:**", targetName),
			Flags:   discordgo.MessageFlagsEphemeral,
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.Button{Label: "🔮 Neverest x3", Style: discordgo.PrimaryButton, CustomID: prefix + "x3"},
						discordgo.Button{Label: "⚡ Sirus x5", Style: discordgo.PrimaryButton, CustomID: prefix + "x5"},
					},
				},
			},
		},
	})
}

func (h *BotHandler) handleAddGuildModalWithRealm(s *discordgo.Session, i *discordgo.InteractionCreate, realm string) {
	s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: fmt.Sprintf("modal_add_guild_%s", realm),
			Title:    fmt.Sprintf("Добавление гильдии (%s)", strings.ToUpper(realm)),
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.TextInput{
							CustomID:    "guild_id",
							Label:       "ID гильдии на Сирусе",
							Style:       discordgo.TextInputShort,
							Placeholder: "Например: 12345",
							Required:    true,
						},
					},
				},
			},
		},
	})
}

func (h *BotHandler) handleAddPlayerModalWithRealm(s *discordgo.Session, i *discordgo.InteractionCreate, realm string) {
	err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: fmt.Sprintf("modal_add_player_%s", realm),
			Title:    fmt.Sprintf("Добавление игрока (%s)", strings.ToUpper(realm)),
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.TextInput{
							CustomID:    "player_name",
							Label:       "Никнейм персонажа",
							Style:       discordgo.TextInputShort,
							Placeholder: "Например: Васяпро",
							Required:    true,
						},
					},
				},
			},
		},
	})
	if err != nil {
		h.Logger.Error("sending modal error", "error", err)
	}
}

func (h *BotHandler) HandlePanelCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: "🐾 **LazyCatBot**\nБыстрые действия — выберите, что показать:\n\n" +
				"🔒 Отслеживание отдельных игроков, дайджест, посещаемость за 4 КД и профили игроков доступны с **премиумом** — нажмите «Премиум». Отчёты по гильдиям работают и без премиума.",
			Flags: discordgo.MessageFlagsEphemeral,
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{Components: []discordgo.MessageComponent{
					discordgo.Button{Label: "📊 Дайджест", Style: discordgo.PrimaryButton, CustomID: "panel_digest"},
					discordgo.Button{Label: "🗓 Посещаемость", Style: discordgo.PrimaryButton, CustomID: "panel_attendance"},
					discordgo.Button{Label: "🏆 Топ", Style: discordgo.SecondaryButton, CustomID: "panel_top"},
					discordgo.Button{Label: "🌀 Мифик", Style: discordgo.SecondaryButton, CustomID: "panel_topm"},
					discordgo.Button{Label: "🐾 Премиум", Style: discordgo.SuccessButton, CustomID: "premium_open"},
					discordgo.Button{Label: "✉️ Разработчик", Style: discordgo.SecondaryButton, CustomID: "support_open"},
				}},
			},
		},
	})
}

func (h *BotHandler) HandleMenuCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !hasManageChannels(i) {
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "⛔ Управление трекингом доступно участникам с правом «Управление каналами».",
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	guilds, _ := h.SubStore.GetGuildsByChannel(i.ChannelID)
	players, _ := h.PlayerSubStore.GetPlayersByChannel(i.ChannelID)

	var rows []discordgo.MessageComponent

	mythicEnabled := h.SubStore.IsMythicReportsEnabled(i.ChannelID)

	rows = append(rows, discordgo.ActionsRow{
		Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "🏰 Добавить гильдию", Style: discordgo.PrimaryButton, CustomID: "btn_add_guild"},
			discordgo.Button{Label: "👤 Добавить игрока (🐾)", Style: discordgo.PrimaryButton, CustomID: "btn_add_player"},
			discordgo.Button{
				Label:    map[bool]string{true: "🔔 Мифик: ВКЛ", false: "🔕 Мифик: ВЫКЛ"}[mythicEnabled],
				Style:    map[bool]discordgo.ButtonStyle{true: discordgo.SuccessButton, false: discordgo.SecondaryButton}[mythicEnabled],
				CustomID: "toggle_mythic_reports",
			},
			discordgo.Button{Label: "🐾 Премиум", Style: discordgo.SecondaryButton, CustomID: "premium_open"},
		},
	})

	if len(guilds) > 0 {
		for _, gID := range guilds {
			enabled := h.SubStore.IsReportsEnabled(gID, i.ChannelID)

			guildRow := discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.Button{
						Label:    fmt.Sprintf("Удалить Гильдия ID: %d", gID),
						Style:    discordgo.DangerButton,
						CustomID: fmt.Sprintf("remove_guild_%d", gID),
					},
					discordgo.Button{
						Label:    map[bool]string{true: "🔔 Отчеты: ВКЛЮЧЕНЫ", false: "🔕 Отчеты: ВЫКЛЮЧЕНЫ"}[enabled],
						Style:    map[bool]discordgo.ButtonStyle{true: discordgo.SuccessButton, false: discordgo.SecondaryButton}[enabled],
						CustomID: fmt.Sprintf("toggle_reports_%d", gID),
					},
				},
			}
			rows = append(rows, guildRow)

			if len(rows) >= 5 {
				break
			}
		}
	}

	if len(players) > 0 {
		var playerButtons []discordgo.MessageComponent
		for pID, pName := range players {
			playerButtons = append(playerButtons, discordgo.Button{
				Label:    fmt.Sprintf("✖️Удалить %s", pName),
				Style:    discordgo.DangerButton,
				CustomID: fmt.Sprintf("remove_player_%d", pID),
			})
			if len(playerButtons) == 5 {
				rows = append(rows, discordgo.ActionsRow{Components: playerButtons})
				playerButtons = []discordgo.MessageComponent{}
			}
			if len(rows) >= 5 {
				break
			}
		}
		if len(playerButtons) > 0 && len(rows) < 5 {
			rows = append(rows, discordgo.ActionsRow{Components: playerButtons})
		}
	}

	menuContent := "⚙️ **Управление трекингом в этом канале**"
	if h.isPremiumChannel(i) {
		menuContent += "\n✅ Премиум активен для всего сервера."
	} else {
		menuContent += "\n🐾 **Премиум для всего сервера:** отчёты без очереди, отслеживание отдельных игроков, рейтинги за 4 КД, дайджест, посещаемость и профили игроков. Гильдии отслеживаются и без премиума. Нажмите кнопку «Премиум»."
	}

	s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content:    menuContent,
			Components: rows,
			Flags:      discordgo.MessageFlagsEphemeral,
		},
	})
}

func (h *BotHandler) HandleTopMCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	// Acknowledge immediately: building the boss menus reads the shared single
	// SQLite connection, which can be busy with a background sync. Without an
	// early ACK Discord shows "Ошибка взаимодействия" after 3 seconds.
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	}); err != nil {
		h.Logger.Error("top: defer interaction error", "error", err)
		return
	}

	reply := func(content string, components []discordgo.MessageComponent) {
		edit := &discordgo.WebhookEdit{}
		if content != "" {
			edit.Content = &content
		}
		if components != nil {
			edit.Components = &components
		}
		if _, err := s.InteractionResponseEdit(i.Interaction, edit); err != nil {
			h.Logger.Error("top: edit interaction error", "error", err)
		}
	}

	subs, err := h.SubStore.GetGuildSubsByChannel(i.ChannelID)
	if err != nil || len(subs) == 0 {
		reply("❌ В этом канале не настроено отслеживание гильдий.", nil)
		return
	}

	realm := subs[0].Realm
	actualRaids, err := h.arStore.GetActualRaids(realm)
	if err != nil {
		h.Logger.Error("Error getting actual raids", "error", err)
		reply("❌ Ошибка при получении актуальных рейдов из базы данных.", nil)
		return
	}

	if len(actualRaids) == 0 {
		reply("📭 Список актуальных рейдов пуст", nil)
		return
	}

	var raidIDs []int
	bossesByRaid := make(map[int][]int)
	seenRaids := make(map[int]bool)
	seenBosses := make(map[int]map[int]bool)

	for _, ar := range actualRaids {
		if !seenRaids[ar.RaidID] {
			seenRaids[ar.RaidID] = true
			raidIDs = append(raidIDs, ar.RaidID)
		}
		// Duplicate (raid, boss) rows would produce duplicate select-option
		// values, which Discord rejects.
		if seenBosses[ar.RaidID] == nil {
			seenBosses[ar.RaidID] = make(map[int]bool)
		}
		if !seenBosses[ar.RaidID][ar.BossID] {
			seenBosses[ar.RaidID][ar.BossID] = true
			bossesByRaid[ar.RaidID] = append(bossesByRaid[ar.RaidID], ar.BossID)
		}
	}

	var rows []discordgo.MessageComponent

	for _, raidID := range raidIDs {
		raidName := sirus.GetRaidNameByID(raidID)
		if raidName == "" {
			raidName = fmt.Sprintf("Рейд %d", raidID)
		}

		var options []discordgo.SelectMenuOption
		bossIDs := bossesByRaid[raidID]

		for _, bossID := range bossIDs {
			bossName := sirus.GetBossName(raidID, bossID)
			if bossName == "" {
				bossName = fmt.Sprintf("Босс ID %d", bossID)
			}

			options = append(options, discordgo.SelectMenuOption{
				Label:       fmt.Sprintf("%s (⚔️ DPS)", bossName),
				Value:       fmt.Sprintf("top_dps_%d_%d", raidID, bossID),
				Description: fmt.Sprintf("Топ DPS на боссе %s", bossName),
				Emoji: &discordgo.ComponentEmoji{
					Name: "⚔️",
				},
			})

			options = append(options, discordgo.SelectMenuOption{
				Label:       fmt.Sprintf("%s (🌿 HPS)", bossName),
				Value:       fmt.Sprintf("top_hps_%d_%d", raidID, bossID),
				Description: fmt.Sprintf("Топ HPS на боссе %s", bossName),
				Emoji: &discordgo.ComponentEmoji{
					Name: "🌿",
				},
			})
		}

		if len(options) == 0 {
			continue
		}

		// Discord caps a select menu at 25 options and a message at 5 component
		// rows. Split a large raid into several select menus so no boss/role is
		// silently truncated; extra rows are sent as follow-up messages below.
		const maxSelectOptions = 25
		totalChunks := (len(options) + maxSelectOptions - 1) / maxSelectOptions

		for chunk := 0; chunk < totalChunks; chunk++ {
			start := chunk * maxSelectOptions
			end := start + maxSelectOptions
			if end > len(options) {
				end = len(options)
			}

			customID := fmt.Sprintf("select_raid_%d", raidID)
			placeholder := fmt.Sprintf("🏰 %s", raidName)
			if totalChunks > 1 {
				customID = fmt.Sprintf("select_raid_%d_%d", raidID, chunk+1)
				placeholder = fmt.Sprintf("🏰 %s (%d/%d)", raidName, chunk+1, totalChunks)
			}

			menu := discordgo.SelectMenu{
				CustomID:    customID,
				Placeholder: placeholder,
				MenuType:    discordgo.StringSelectMenu,
				Options:     options[start:end],
			}
			rows = append(rows, discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{menu},
			})
		}
	}
	if len(rows) == 0 {
		reply("📭 Список актуальных боссов пуст", nil)
		return
	}

	const maxRowsPerMessage = 5
	content := "🏆 **Выберите босса и роль** — период рейтинга выберете следующим шагом (2 КД бесплатно, 4 КД и всё время — с премиумом):"
	if len(rows) <= maxRowsPerMessage {
		reply(content, rows)
		return
	}

	reply(content, rows[:maxRowsPerMessage])
	for start := maxRowsPerMessage; start < len(rows); start += maxRowsPerMessage {
		end := start + maxRowsPerMessage
		if end > len(rows) {
			end = len(rows)
		}
		if _, err := s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
			Content:    "🏆 **Выберите босса и роль** (продолжение):",
			Components: rows[start:end],
		}); err != nil {
			h.Logger.Error("top: followup menu error", "error", err)
		}
	}
}

func (h *BotHandler) HandleTopMMythicCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	l := h.Logger.With(
		"command", "topm",
		"guild_id", i.GuildID,
		"user", i.Member.User.Username,
	)

	l.Info("generating mythic guild ranking")

	s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	})

	subs, err := h.SubStore.GetGuildSubsByChannel(i.ChannelID)
	if err != nil || len(subs) == 0 {
		s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Content: pointer("❌ В этом канале не настроено отслеживание гильдий."),
		})
		l.Error("empty guilds tracked list", "error", err)
		return
	}
	targetSub := subs[0]

	guids, err := h.GMStore.GetPlayersByGuildID(targetSub.Realm, targetSub.GuildID)
	if err != nil {
		s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Content: pointer("❌ Ошибка при получении участников гильдии."),
		})
		l.Error("getting guild members error", "error", err)
		return
	}
	if len(guids) == 0 {
		s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Content: pointer("📭 В базе нет данных об участниках этой гильдии."),
		})
		return
	}

	players, err := h.MythicStore.GetGuildMythicPlayers(targetSub.Realm, guids)
	if err != nil {
		s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Content: pointer("❌ Ошибка при получении мифик-рейтинга."),
		})
		l.Error("getting guild mythic players error", "error", err)
		return
	}
	if len(players) == 0 {
		s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Content: pointer("📭 Мифик-рейтинг отсутствует."),
		})
		l.Info("empty mythic leaderboard for guild")
		return
	}

	guildName := "Рейтинг гильдии"
	if n, err := h.SubStore.GetGuildName(targetSub.GuildID, targetSub.Realm); err == nil && n != "" {
		guildName = n
	}

	img, err := RenderMythicGuildTopImage(guildName, targetSub.Realm, players)
	if err != nil {
		s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Content: pointer("❌ Ошибка при генерации изображения."),
		})
		l.Error("mythic top image generation error", "error", err)
		return
	}
	s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Files: []*discordgo.File{
			{
				Name:   "topm.png",
				Reader: bytes.NewReader(img),
			},
		},
	})
}

func (h *BotHandler) HandleSlashCommands(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.ApplicationCommandData()

	l := h.Logger.With(
		"command", data.Name,
		"guild_id", i.GuildID,
		"user", i.Member.User.Username,
	)

	l.Info("slash command received")

	channelID := i.ChannelID
	switch data.Name {
	case "menu":
		h.HandleMenuCommand(s, i)
	case "panel":
		h.HandlePanelCommand(s, i)
	case "list":
		guilds, err := h.SubStore.GetGuildsByChannel(channelID)
		if err != nil {
			s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Content: "❌ Ошибка при получении списка гильдий.",
					Flags:   discordgo.MessageFlagsEphemeral,
				},
			})
			l.Error("Getting guilds list error", "error", err)
			return
		}

		if len(guilds) == 0 {
			s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Content: "В этом канале не отслеживается ни одна гильдия.",
				},
			})
			return
		}

		var content strings.Builder
		content.WriteString("📊 **Отслеживаемые гильдии в этом канале:**\n")
		for _, id := range guilds {
			fmt.Fprintf(&content, "— Гильдия ID `%d`\n", id)
		}

		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: content.String(),
			},
		})
	case "top":
		h.HandleTopMCommand(s, i)

	case "topm":
		h.HandleTopMMythicCommand(s, i)

	case "premium":
		h.HandlePremiumCommand(s, i)

	case "grantpremium":
		h.HandleGrantPremiumCommand(s, i)

	case "attendance":
		h.HandleAttendanceCommand(s, i)

	case "digest":
		h.HandleDigestCommand(s, i)

	case "profile":
		h.HandleProfileCommand(s, i)

	case "listcats":
		characters, err := h.PlayerSubStore.GetPlayersByChannel(channelID)
		if err != nil {
			l.Error("listcats error", "error", err)
			return
		}
		if len(characters) == 0 {
			s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Content: "В этом канале не отслеживается ни один игрок.",
				},
			})
			return
		}
		var content strings.Builder
		content.WriteString("📊 **Отслеживаемые игроки в этом канале:**\n")
		for id, name := range characters {
			fmt.Fprintf(&content, "— Игрок ID `%d`, Имя `%s`\n", id, name)
		}
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: content.String(),
			},
		})

	case "help":
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Embeds: []*discordgo.MessageEmbed{
					{
						Title: "🐈 Справка LazyCatBot",
						Description: "**⚠️ Не приходят отчёты?** Проверьте, что у бота есть права **Просмотр канала** и **Отправка сообщений** в этом канале. Без них бот не сможет писать сюда.\n\n" +

							"**Настройка бота:**\n" +
							"1. Создайте текстовый канал (например, #raid-alerts) и **выдайте боту права на чтение и отправку сообщений в него**.\n" +
							"2. В этом канале введите /menu — откроется меню с кнопками.\n" +
							"3. Нажмите «Добавить гильдию», выберите сервер и введите ID гильдии. Отслеживание отдельных игроков («Добавить игрока») доступно только с премиумом.\n" +
							"Бот сразу начнёт мониторинг. Если отчёт отправился — всё работает, можно в /menu отключить лишние типы отчётов.\n\n" +

							"**Команды:**\n" +
							"**/menu** Вызывает меню с настройкой подписок бота, трекинга и т.д. (Требует права Управление каналами)\n" +
							"**/top** Открывает меню с кнопками, нажав на которые можно отправить рейтинги по чек боссам среди игроков гильдии.\n" +
							"**/topm** Показывает мифик-рейтинг (Рио) среди участников гильдии — таблица с Илвл, зодиаком, чёрными бриллиантами и лучшим ключом.\n" +
							"**/premium** — Премиум для всего сервера: статус, активация и подробная инструкция.\n" +
							"**/attendance** — Посещаемость гильдии за 4 КД (премиум).\n" +
							"**/digest** — Дайджест гильдии за последнюю неделю: топ DPS/HPS, мифик и посещаемость (премиум).\n" +
							"**/panel** — Панель с кнопками быстрых действий.\n" +
							"**/profile** — Профиль игрока по киллам и рейдам (премиум).\n" +
							"**/list** — Список отслеживаемых гильдий в данном канале.\n" +
							"**/listcats** — Список отслеживаемых игроков в данном канале.\n" +
							"**/support** — Связаться с разработчиком. Ответ придёт в личные сообщения от бота.\n" +
							"**/removechannel** — Полностью убрать этот канал из отслеживания (гильдии, игроки, отчёты). Требует права Управление каналами.\n" +
							"**/help** — Показать это сообщение.\n",
						Color: 0xf1c40f,
					},
				},
				Components: []discordgo.MessageComponent{
					discordgo.ActionsRow{Components: []discordgo.MessageComponent{
						discordgo.Button{Label: "✉️ Связаться с разработчиком", Style: discordgo.PrimaryButton, CustomID: "support_open"},
					}},
				},
			},
		})

	case "support":
		h.HandleSupportCommand(s, i)

	case "reply":
		h.HandleReplyCommand(s, i)

	case "removechannel":
		err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseModal,
			Data: &discordgo.InteractionResponseData{
				CustomID: "confirm_remove_channel",
				Title:    "Удалить канал из отслеживания",
				Components: []discordgo.MessageComponent{
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.TextInput{
								CustomID: "confirm_warning",
								Label:    "Предупреждение",
								Style:    discordgo.TextInputParagraph,
								Required: false,
								Value:    "Бот безвозвратно удалит ВСЁ, что связано с этим каналом: подписки на гильдии и игроков, историю отправленных отчётов и настройки канала. Действие нельзя отменить. Нажмите «Отправить», чтобы подтвердить удаление, или закройте это окно, чтобы отказаться.",
							},
						},
					},
				},
			},
		})
		if err != nil {
			h.Logger.Error("Remove channel: open confirm modal error", "error", err, "channel_id", channelID)
		}

	case "resync":
		if !h.isAdmin(i) {
			s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Content: "⛔ У вас нет прав на эту команду.",
					Flags:   discordgo.MessageFlagsEphemeral,
				},
			})
			return
		}
		if h.ResyncFunc == nil {
			s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Content: "❌ Функция пересчёта не подключена.",
					Flags:   discordgo.MessageFlagsEphemeral,
				},
			})
			return
		}
		var realm string
		force := false
		for _, o := range data.Options {
			switch o.Name {
			case "realm":
				realm = o.StringValue()
			case "force":
				force = o.BoolValue()
			}
		}
		desc := "все серверы"
		if realm != "" {
			desc = realm
		}
		h.ResyncFunc(realm, force)
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: fmt.Sprintf("🔄 Запущен пересчёт рейтингов: **%s** (force=%v).", desc, force),
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
	}
}

func (h *BotHandler) isAdmin(i *discordgo.InteractionCreate) bool {
	uid := ""
	if i.Member != nil && i.Member.User != nil {
		uid = i.Member.User.ID
	} else if i.User != nil {
		uid = i.User.ID
	}
	return uid != "" && uid == h.AdminUserID
}

func (h *BotHandler) GuildCreate(s *discordgo.Session, g *discordgo.GuildCreate) {
	var channelID string
	if g.SystemChannelID != "" {
		channelID = g.SystemChannelID
	} else {
		for _, ch := range g.Channels {
			if ch.Type == discordgo.ChannelTypeGuildText {
				channelID = ch.ID
				break
			}
		}
	}

	if channelID == "" {
		h.Logger.Info("empty channel ID")
		return
	}

	// Remember the welcome channel so we can notify the guild later (e.g. when
	// the bot has no permission to post reports to a subscribed channel).
	if err := h.SubStore.SetWelcomeChannel(g.ID, channelID); err != nil {
		h.Logger.Error("Save welcome channel err", "error", err, "discord_guild_id", g.ID)
	}

	if h.SubStore.IsDiscordGuildSubscribed(g.ID) {
		h.Logger.Info("guild already subscribed", "discord_guild_id", g.ID)
		return
	}

	premium := "**🐾 Премиум для всего сервера**\n" +
		"Отчёты без очереди, отслеживание отдельных игроков, рейтинги за 4 КД, еженедельный дайджест, посещаемость и профили игроков. Один раз на весь сервер — все каналы. Отчёты по гильдиям работают и без премиума."
	if h.PremiumPricing.MonthlyUSD > 0 {
		premium += fmt.Sprintf(" Стоимость: **$%d/мес**.", h.PremiumPricing.MonthlyUSD)
	}

	embed := &discordgo.MessageEmbed{
		Title: "🐈 LazyCatBot подключён",
		Description: "**Быстрый старт**\n" +
			"1. Выдайте боту права **Просмотр канала** и **Отправка сообщений** в канале для отчётов.\n" +
			"2. Введите комманду /menu в том канале и добавьте гильдию (отслеживание отдельных игроков — с премиумом).\n" +
			premium + "\n\n" +
			"Подробная справка и все команды: `/help`.",
		Color: 0xf1c40f,
	}

	s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Embeds: []*discordgo.MessageEmbed{embed},
		Components: []discordgo.MessageComponent{
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.Button{Label: "⚙️ Настроить", Style: discordgo.PrimaryButton, CustomID: "open_menu"},
				discordgo.Button{Label: "🐾 Премиум", Style: discordgo.SuccessButton, CustomID: "premium_open"},
			}},
		},
	})
}
