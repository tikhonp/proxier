-- +goose Up
-- ResultsSince and LastExternal need time order across endpoints and vantage points.
-- A failed proxy test calls LastExternal while it holds SQLite's write connection.
CREATE INDEX servers_check_results_history ON servers_check_results(server_id, kind, at);

-- +goose Down
DROP INDEX servers_check_results_history;
