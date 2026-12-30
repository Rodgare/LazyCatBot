package storage

import (
	"LazyCatBot/internal/models"
	"database/sql"
)

type ActualRaidsStorage struct {
	db *sql.DB
}

func NewActualRaidsStorage(db *sql.DB) *ActualRaidsStorage {
	return &ActualRaidsStorage{db: db}
}

// ReplaceActualRaids atomically swaps the stored "actual" raid/boss list for a
// realm. It deletes the realm's rows and inserts the new set in one
// transaction, so readers never observe an empty or partial list while a sync
// is running.
func (s *ActualRaidsStorage) ReplaceActualRaids(realm string, rows []models.ActualRaid) error {
	if realm == "" {
		realm = "x3"
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM actual_raids WHERE realm = ?`, realm); err != nil {
		return err
	}

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO actual_raids (raid_id, boss_id, realm) VALUES (?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, row := range rows {
		if _, err := stmt.Exec(row.RaidID, row.BossID, realm); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *ActualRaidsStorage) GetActualRaids(realm string) ([]models.ActualRaid, error) {
	if realm == "" {
		realm = "x3"
	}
	query := `SELECT raid_id, boss_id FROM actual_raids WHERE realm = ? ORDER BY raid_id DESC, boss_id ASC`
	rows, err := s.db.Query(query, realm)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var raids []models.ActualRaid
	for rows.Next() {
		var raid models.ActualRaid
		err := rows.Scan(&raid.RaidID, &raid.BossID)
		if err != nil {
			return nil, err
		}
		raids = append(raids, raid)
	}

	return raids, nil
}
