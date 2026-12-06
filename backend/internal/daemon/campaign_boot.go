package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/campaign"
)

// An ordinary AO installation has no campaign plan. The fresh profile can be
// provisioned with empty Chat sessions before its exact thread bindings exist.
func campaignResolver(lifetime context.Context, dataDir string, runtimeFor func(string) campaign.Runtime, log *slog.Logger) httpd.ResolveCampaign {
	var mu sync.Mutex
	var service *campaign.Service
	var selected string
	return func(ctx context.Context, id string) (*campaign.Service, error) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if service != nil {
			if id != selected {
				return nil, fs.ErrNotExist
			}
			return service, nil
		}
		path := filepath.Join(dataDir, "campaign", "plan.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var header struct {
			ProjectID string `json:"project_id"`
		}
		if err = json.Unmarshal(raw, &header); err != nil {
			return nil, fmt.Errorf("read campaign plan: %w", err)
		}
		if header.ProjectID == "" {
			return nil, errors.New("campaign plan has no project ID")
		}
		if header.ProjectID != id {
			return nil, fs.ErrNotExist
		}
		candidate, err := campaign.NewWithLifecycle(lifetime, dataDir, runtimeFor(id))
		if err != nil {
			return nil, err
		}
		if _, err = candidate.View(ctx, id); err != nil {
			return nil, err
		}
		selected, service = id, candidate
		go func() {
			timer := time.NewTicker(5 * time.Second)
			defer timer.Stop()
			for {
				select {
				case <-lifetime.Done():
					return
				case <-timer.C:
					if _, err := candidate.Tick(lifetime); err != nil && lifetime.Err() == nil {
						log.Warn("campaign reconciliation", "project", id, "error", err)
					}
				}
			}
		}()
		return service, nil
	}
}
