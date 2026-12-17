package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
)

func endpointHash(endpoint string) string {
	sum := sha256.Sum256([]byte(endpoint))
	return hex.EncodeToString(sum[:])
}

func (s *Store) SavePushSubscription(ctx context.Context, userID, endpoint, subscriptionJSON string) error {
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO push_subscriptions (user_id, endpoint_hash, endpoint, subscription) VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE subscription = VALUES(subscription)",
		userID, endpointHash(endpoint), endpoint, subscriptionJSON)
	return err
}

func (s *Store) DeletePushSubscription(ctx context.Context, userID, endpoint string) error {
	_, err := s.db.ExecContext(ctx,
		"DELETE FROM push_subscriptions WHERE user_id = ? AND endpoint_hash = ?", userID, endpointHash(endpoint))
	return err
}

func (s *Store) GetPushSubscriptions(ctx context.Context, userID string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT endpoint, subscription FROM push_subscriptions WHERE user_id = ?", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	subs := map[string]string{}
	for rows.Next() {
		var endpoint, sub string
		if err := rows.Scan(&endpoint, &sub); err != nil {
			return nil, err
		}
		subs[endpoint] = sub
	}
	return subs, rows.Err()
}
