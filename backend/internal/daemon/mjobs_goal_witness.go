package daemon

import (
	"context"
	"database/sql"
	"errors"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type nativeGoalWitness struct{ ID, Objective, Status string }

func openNativeGoalWitness(home string) (*sql.DB, error) {
	p := filepath.Join(home, "goals_1.sqlite")
	if _, err := os.Stat(p); err != nil {
		return nil, errors.New("native goal witness database unavailable")
	}
	path := filepath.ToSlash(p)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(1000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}
func readNativeGoalWitness(ctx context.Context, home, thread string) (nativeGoalWitness, bool, error) {
	if thread == "" {
		return nativeGoalWitness{}, false, errors.New("empty native thread")
	}
	db, err := openNativeGoalWitness(home)
	if err != nil {
		return nativeGoalWitness{}, false, err
	}
	defer db.Close()
	var w nativeGoalWitness
	err = db.QueryRowContext(ctx, "SELECT goal_id,objective,status FROM thread_goals WHERE thread_id=?", thread).Scan(&w.ID, &w.Objective, &w.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return w, false, nil
	}
	if err != nil {
		return w, false, errors.New("native goal witness query failed")
	}
	if _, err = uuid.Parse(w.ID); err != nil {
		return w, false, errors.New("native goal UUID invalid")
	}
	return w, true, nil
}
func readNativeActiveGoals(ctx context.Context, home string) (map[string]bool, error) {
	db, err := openNativeGoalWitness(home)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT thread_id FROM thread_goals WHERE status='active'")
	if err != nil {
		return nil, errors.New("native active goal inventory unavailable")
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var thread string
		if err = rows.Scan(&thread); err != nil {
			return nil, err
		}
		if thread != "" {
			out[thread] = true
		}
	}
	return out, rows.Err()
}

// Read all native goals from a read-only SQLite snapshot for fleet reconciliation.
// Invalid UUIDs are never considered proven native identities.
func readNativeGoalInventory(ctx context.Context, home string) (map[string]nativeGoalWitness, error) {
	db, err := openNativeGoalWitness(home)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT thread_id,goal_id,objective,status FROM thread_goals")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]nativeGoalWitness{}
	for rows.Next() {
		var thread string
		var w nativeGoalWitness
		if err = rows.Scan(&thread, &w.ID, &w.Objective, &w.Status); err != nil {
			return nil, err
		}
		if thread != "" && w.Objective != "" {
			if _, err = uuid.Parse(w.ID); err == nil {
				out[thread] = w
			}
		}
	}
	return out, rows.Err()
}
