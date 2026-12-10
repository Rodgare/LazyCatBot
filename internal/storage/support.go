package storage

import (
	"database/sql"
	"time"

	_ "modernc.org/sqlite"
)

// SupportTicket is a developer-contact request submitted through the bot.
// The bot keeps the submitter's DM channel so the developer can reply there,
// and the ticket message in the support channel for traceability.
type SupportTicket struct {
	ID              int64
	UserID          string
	GuildID         string
	ChannelID       string
	Message         string
	DMChannelID     string
	TicketChannelID string
	TicketMessageID string
	Status          string
	CreatedAt       int64
	UpdatedAt       int64
}

type SupportStorage struct {
	db *sql.DB
}

func NewSupportStorage(db *sql.DB) *SupportStorage {
	return &SupportStorage{db: db}
}

// Create stores a new open ticket and returns it with the assigned ID.
func (s *SupportStorage) Create(t SupportTicket) (*SupportTicket, error) {
	now := time.Now().Unix()
	res, err := s.db.Exec(`INSERT INTO support_tickets
		(user_id, guild_id, channel_id, message, dm_channel_id, ticket_channel_id, ticket_message_id, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'open', ?, ?)`,
		t.UserID, t.GuildID, t.ChannelID, t.Message, t.DMChannelID, t.TicketChannelID, t.TicketMessageID, now, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	t.ID = id
	t.Status = "open"
	t.CreatedAt = now
	t.UpdatedAt = now
	return &t, nil
}

// SetTicketMessage records where the ticket was posted so replies can reference it.
func (s *SupportStorage) SetTicketMessage(id int64, channelID, messageID string) error {
	_, err := s.db.Exec(`UPDATE support_tickets SET ticket_channel_id = ?, ticket_message_id = ?, updated_at = ? WHERE id = ?`,
		channelID, messageID, time.Now().Unix(), id)
	return err
}

// Get returns a ticket by ID.
func (s *SupportStorage) Get(id int64) (*SupportTicket, error) {
	var t SupportTicket
	err := s.db.QueryRow(`SELECT id, user_id, guild_id, channel_id, message, dm_channel_id,
		ticket_channel_id, ticket_message_id, status, created_at, updated_at
		FROM support_tickets WHERE id = ?`, id).Scan(
		&t.ID, &t.UserID, &t.GuildID, &t.ChannelID, &t.Message, &t.DMChannelID,
		&t.TicketChannelID, &t.TicketMessageID, &t.Status, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}

// LastTicketAt returns when the user last opened a ticket, or zero when none.
func (s *SupportStorage) LastTicketAt(userID string) (int64, error) {
	var ts sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(created_at) FROM support_tickets WHERE user_id = ?`, userID).Scan(&ts)
	if err != nil {
		return 0, err
	}
	return ts.Int64, nil
}

// MarkAnswered flips an open ticket to answered.
func (s *SupportStorage) MarkAnswered(id int64) error {
	_, err := s.db.Exec(`UPDATE support_tickets SET status = 'answered', updated_at = ? WHERE id = ?`,
		time.Now().Unix(), id)
	return err
}
