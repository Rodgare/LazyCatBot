package discord

import (
	"LazyCatBot/internal/storage"
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// supportCooldown is the minimum gap between two tickets from the same user, to
// keep the developer channel from being flooded.
const supportCooldown = 5 * time.Minute

func interactionUserID(i *discordgo.InteractionCreate) string {
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User.ID
	}
	if i.User != nil {
		return i.User.ID
	}
	return ""
}

func interactionUserName(i *discordgo.InteractionCreate) string {
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User.Username
	}
	if i.User != nil {
		return i.User.Username
	}
	return ""
}

func (h *BotHandler) supportDisabled(s *discordgo.Session, i *discordgo.InteractionCreate) {
	s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: "📨 Связь с разработчиком пока не настроена на этом инстансе.",
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

// openSupportModal presents the message box shown from the "Связаться с
// разработчиком" button or the /support command.
func (h *BotHandler) openSupportModal(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if h.SupportStore == nil || (h.SupportChannel == "" && h.AdminUserID == "") {
		h.supportDisabled(s, i)
		return
	}
	err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: "support_submit",
			Title:    "Связаться с разработчиком",
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{Components: []discordgo.MessageComponent{
					discordgo.TextInput{
						CustomID:    "support_message",
						Label:       "Опишите проблему или вопрос",
						Style:       discordgo.TextInputParagraph,
						Placeholder: "Что случилось, что вы ожидали, в каком канале…",
						Required:    true,
						MinLength:   5,
						MaxLength:   1800,
					},
				}},
			},
		},
	})
	if err != nil {
		h.Logger.Error("Support: open modal error", "error", err)
	}
}

// HandleSupportCommand implements the /support slash command.
func (h *BotHandler) HandleSupportCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	h.openSupportModal(s, i)
}

// handleSupportSubmit delivers the submitted ticket to the developer channel
// and/or the admin DM, then confirms to the user. It remembers the user's DM
// channel so a later /reply can reach them.
func (h *BotHandler) handleSupportSubmit(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.ModalSubmitData()
	var message string
	for _, row := range data.Components {
		actionRow, ok := row.(*discordgo.ActionsRow)
		if !ok {
			continue
		}
		for _, comp := range actionRow.Components {
			if in, ok := comp.(*discordgo.TextInput); ok && in.CustomID == "support_message" {
				message = strings.TrimSpace(in.Value)
			}
		}
	}

	userID := interactionUserID(i)
	if message == "" || userID == "" {
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "❌ Сообщение пустое. Попробуйте снова.",
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	if h.SupportStore == nil {
		h.supportDisabled(s, i)
		return
	}
	if last, err := h.SupportStore.LastTicketAt(userID); err == nil && last > 0 {
		if wait := time.Until(time.Unix(last, 0).Add(supportCooldown)); wait > 0 {
			s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Content: fmt.Sprintf("⏳ Вы недавно уже писали разработчику. Попробуйте снова через %d мин.", int(wait.Minutes())+1),
					Flags:   discordgo.MessageFlagsEphemeral,
				},
			})
			return
		}
	}

	// Open (or reuse) the DM channel so the developer can reply there.
	dmChannelID := ""
	if ch, err := s.UserChannelCreate(userID); err == nil && ch != nil {
		dmChannelID = ch.ID
	}

	ticket := storage.SupportTicket{
		UserID:      userID,
		GuildID:     i.GuildID,
		ChannelID:   i.ChannelID,
		Message:     message,
		DMChannelID: dmChannelID,
	}
	created, err := h.SupportStore.Create(ticket)
	if err != nil {
		h.Logger.Error("Support: create ticket error", "error", err, "user_id", userID)
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "❌ Не удалось отправить сообщение. Попробуйте позже.",
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	embed := h.buildTicketEmbed(i, created)
	if h.SupportChannel != "" {
		if msg, err := s.ChannelMessageSendEmbed(h.SupportChannel, embed); err == nil && msg != nil {
			_ = h.SupportStore.SetTicketMessage(created.ID, msg.ChannelID, msg.ID)
		} else if err != nil {
			h.Logger.Warn("Support: send to support channel err", "error", err, "channel", h.SupportChannel)
		}
	}
	if h.AdminUserID != "" && h.AdminUserID != h.SupportChannel {
		if dm, err := s.UserChannelCreate(h.AdminUserID); err == nil && dm != nil {
			_, _ = s.ChannelMessageSendEmbed(dm.ID, embed)
		}
	}

	s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: fmt.Sprintf("✅ Сообщение отправлено разработчику (заявка **#%d**).\nОтвет придёт вам в личные сообщения от бота — не блокируйте ЛС.", created.ID),
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

func (h *BotHandler) buildTicketEmbed(i *discordgo.InteractionCreate, t *storage.SupportTicket) *discordgo.MessageEmbed {
	name := interactionUserName(i)
	fields := []*discordgo.MessageEmbedField{
		{Name: "Пользователь", Value: fmt.Sprintf("<@%s> (`%s`)", t.UserID, name), Inline: true},
		{Name: "Заявка", Value: fmt.Sprintf("#%d", t.ID), Inline: true},
	}
	if t.GuildID != "" {
		fields = append(fields, &discordgo.MessageEmbedField{Name: "Сервер", Value: t.GuildID, Inline: true})
	}
	if t.ChannelID != "" {
		fields = append(fields, &discordgo.MessageEmbedField{Name: "Канал", Value: fmt.Sprintf("<#%s>", t.ChannelID), Inline: true})
	}
	fields = append(fields, &discordgo.MessageEmbedField{Name: "Сообщение", Value: t.Message, Inline: false})

	return &discordgo.MessageEmbed{
		Title:       "📨 Обращение в поддержку",
		Description: fmt.Sprintf("Ответить: `/reply id:%d текст:<ответ>`", t.ID),
		Color:       0x3498db,
		Fields:      fields,
	}
}

// HandleReplyCommand lets the developer answer a ticket. The reply is sent to
// the user's DM when possible, otherwise posted in the original channel with a
// ping so the user still sees it.
func (h *BotHandler) HandleReplyCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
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
	if h.SupportStore == nil {
		h.supportDisabled(s, i)
		return
	}

	data := i.ApplicationCommandData()
	var id int64
	var text string
	for _, o := range data.Options {
		switch o.Name {
		case "id":
			id = o.IntValue()
		case "text":
			text = strings.TrimSpace(o.StringValue())
		}
	}
	if id <= 0 || text == "" {
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "❌ Укажите номер заявки и текст ответа.",
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	ticket, err := h.SupportStore.Get(id)
	if err != nil {
		h.Logger.Error("Support: get ticket error", "error", err, "id", id)
	}
	if ticket == nil {
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: fmt.Sprintf("❌ Заявка #%d не найдена.", id),
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	notice := fmt.Sprintf("📬 **Ответ разработчика по заявке #%d:**\n\n%s", ticket.ID, text)
	delivered := false
	delivery := ""

	if ticket.DMChannelID != "" {
		if _, err := s.ChannelMessageSend(ticket.DMChannelID, notice); err == nil {
			delivered = true
			delivery = "личные сообщения"
		}
	}
	if !delivered && ticket.ChannelID != "" {
		mention := fmt.Sprintf("<@%s>, %s", ticket.UserID, notice)
		if _, err := s.ChannelMessageSend(ticket.ChannelID, mention); err == nil {
			delivered = true
			delivery = "канал заявки (пинг)"
		}
	}

	if delivered {
		_ = h.SupportStore.MarkAnswered(ticket.ID)
	}

	status := "✅ Ответ доставлен: " + delivery
	if !delivered {
		status = "⚠️ Не удалось доставить ответ (ЛС закрыты, канал недоступен)."
	}
	s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: status,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}
