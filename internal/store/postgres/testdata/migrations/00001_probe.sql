-- +goose Up
CREATE TABLE migrate_probe (id int PRIMARY KEY);
INSERT INTO migrate_probe VALUES (1);

-- +goose Down
DROP TABLE migrate_probe;
