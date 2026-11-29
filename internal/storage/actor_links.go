package storage

import (
	"context"
)

// MonitorLink is a monitor registration reduced to the instances it joins.
type MonitorLink struct {
	WatcherInstanceID string
	TargetInstanceID  string
}

// LinkedMonitorChannelPrefix begins the monitor channel of a child linked to
// its parent: when the parent ends, its linked children are cancelled.
const LinkedMonitorChannelPrefix = "romancy.link."

// listLinkedTargets implements ListLinkedTargets for every dialect.
func listLinkedTargets(ctx context.Context, conn Executor, ph func(int) string, watcherInstanceID string, limit int) ([]MonitorLink, error) {
	if limit <= 0 {
		limit = 100
	}
	query := `
		SELECT m.watcher_instance_id, m.target_instance_id
		FROM actor_monitors m
		JOIN workflow_instances watcher ON watcher.instance_id = m.watcher_instance_id
		JOIN workflow_instances target ON target.instance_id = m.target_instance_id
		WHERE m.channel LIKE 'romancy.link.%'
		AND watcher.status IN ` + terminalStatusList + `
		AND target.status IN ('running', 'waiting_for_event', 'waiting_for_timer', 'waiting_for_message', 'recurred')`
	args := []any{}
	if watcherInstanceID != "" {
		query += ` AND m.watcher_instance_id = ` + ph(len(args)+1)
		args = append(args, watcherInstanceID)
	}
	query += ` ORDER BY m.id LIMIT ` + ph(len(args)+1)
	args = append(args, limit)

	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var links []MonitorLink
	for rows.Next() {
		var link MonitorLink
		if err := rows.Scan(&link.WatcherInstanceID, &link.TargetInstanceID); err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	return links, rows.Err()
}
