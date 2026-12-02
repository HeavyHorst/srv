package store

import (
	"context"
	"encoding/json"
)

type NanosRelease struct {
	Name, ID, HealthPath string
	Port                 int
	Env                  map[string]string `json:",omitempty"`
	Files                map[string][]byte `json:",omitempty"`
}

type NanosApp struct {
	Name, Pending, NodeID string
	Active, Previous      NanosRelease
	ConfigUploads         map[string][]byte `json:",omitempty"`
	DataSize              int64             `json:",omitempty"`
	DataInitialized       bool              `json:",omitempty"`
}

func (s *Store) NanosApp(ctx context.Context, name string) (app NanosApp, err error) {
	var state []byte
	if err := s.db.QueryRowContext(ctx, `SELECT state FROM nanos_apps WHERE name = ?`, name).Scan(&state); err != nil {
		return app, err
	}
	err = json.Unmarshal(state, &app)
	return app, err
}

// The proxy only needs the route, not the release configuration and uploads.
func (s *Store) NanosActiveRelease(ctx context.Context, name string) (release NanosRelease, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT json_extract(state, '$.Active.Name'), json_extract(state, '$.Active.ID') FROM nanos_apps WHERE name = ?`, name).
		Scan(&release.Name, &release.ID)
	return release, err
}

// SaveNanosApp replaces the route and its release bookkeeping in one commit.
// Callers serialize all app state mutations.
func (s *Store) SaveNanosApp(ctx context.Context, app NanosApp) error {
	state, err := json.Marshal(app)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO nanos_apps (name, state) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET state = excluded.state`, app.Name, string(state))
	return err
}

func (s *Store) ListNanosApps(ctx context.Context) ([]NanosApp, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT state FROM nanos_apps`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var apps []NanosApp
	for rows.Next() {
		var state []byte
		var app NanosApp
		if err := rows.Scan(&state); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(state, &app); err != nil {
			return nil, err
		}
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

func (s *Store) SaveNanosRestore(ctx context.Context, id, appName string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO nanos_restore (instance_id, app_name) VALUES (?, ?) ON CONFLICT(instance_id) DO NOTHING`, id, appName)
	return err
}

func (s *Store) ClearNanosRestore(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM nanos_restore WHERE instance_id = ?`, id)
	return err
}

func (s *Store) NanosRestoreApp(ctx context.Context, id string) (string, error) {
	var app string
	err := s.db.QueryRowContext(ctx, `SELECT app_name FROM nanos_restore WHERE instance_id = ?`, id).Scan(&app)
	return app, err
}
