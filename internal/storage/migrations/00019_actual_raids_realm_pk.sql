-- +goose Up
-- +goose StatementBegin
CREATE TABLE actual_raids_new (
    raid_id INTEGER,
    boss_id INTEGER,
    realm TEXT NOT NULL DEFAULT 'x3',
    PRIMARY KEY (raid_id, boss_id, realm)
);

INSERT OR IGNORE INTO actual_raids_new (raid_id, boss_id, realm)
SELECT raid_id, boss_id, COALESCE(realm, 'x3') FROM actual_raids;

DROP TABLE actual_raids;
ALTER TABLE actual_raids_new RENAME TO actual_raids;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE TABLE actual_raids_old (
    raid_id INTEGER,
    boss_id INTEGER,
    realm TEXT DEFAULT 'x3',
    PRIMARY KEY (raid_id, boss_id)
);

INSERT OR IGNORE INTO actual_raids_old (raid_id, boss_id, realm)
SELECT raid_id, boss_id, COALESCE(realm, 'x3') FROM actual_raids;

DROP TABLE actual_raids;
ALTER TABLE actual_raids_old RENAME TO actual_raids;
-- +goose StatementEnd
