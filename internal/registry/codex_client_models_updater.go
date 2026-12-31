package registry

import (
	"context"
	"net/http"
	"sync"

	log "github.com/sirupsen/logrus"
)

var codexClientModelsURLs = []string{
	"https://raw.githubusercontent.com/router-for-me/models/refs/heads/main/codex_client_models.json",
	"https://models.router-for.me/codex_client_models.json",
}

var codexClientModelsUpdaterOnce sync.Once

var clientCatalog = catalogUpdater{
	filename: "codex_client_models.json",
	label:    "Codex client model refresh",
	restore: func(data []byte, source string) error {
		_, err := loadCodexClientModelsFromBytes(data, source)
		return err
	},
	refresh: tryRefreshCodexClientModels,
}

// StartCodexClientModelsUpdater restores client templates independently from model IDs.
func StartCodexClientModelsUpdater(ctx context.Context, cacheDir string) {
	codexClientModelsUpdaterOnce.Do(func() {
		clientCatalog.start(ctx, cacheDir)
	})
}

func tryRefreshCodexClientModels(ctx context.Context, label string) []byte {
	data, sourceURL := fetchCodexClientModelsFromRemote(ctx)
	if data == nil {
		log.Warnf("%s: fetch failed from all URLs, keeping current data", label)
		return nil
	}

	changed, err := loadCodexClientModelsFromBytes(data, sourceURL)
	if err != nil {
		log.Warnf("%s: fetched catalog rejected, keeping current data: %v", label, err)
		return nil
	}
	if !changed {
		log.Infof("%s completed from %s, no changes detected", label, sourceURL)
	} else {
		log.Infof("%s completed from %s, catalog updated", label, sourceURL)
	}
	return data
}

func fetchCodexClientModelsFromRemote(ctx context.Context) ([]byte, string) {
	client := &http.Client{Timeout: modelsFetchTimeout}
	for _, sourceURL := range codexClientModelsURLs {
		reqCtx, cancel := context.WithTimeout(ctx, modelsFetchTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, sourceURL, nil)
		if err != nil {
			cancel()
			log.Debugf("Codex client models fetch request creation failed for %s: %v", sourceURL, err)
			continue
		}

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			logCatalogFailure(sourceURL, err)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			if errClose := resp.Body.Close(); errClose != nil {
				log.Debugf("Codex client models response close failed for %s: %v", sourceURL, errClose)
			}
			cancel()
			log.Infof("Codex client models fetch returned %d from %s", resp.StatusCode, sourceURL)
			continue
		}

		data, errRead := readCatalog(resp.Body)
		errClose := resp.Body.Close()
		cancel()
		if errRead != nil {
			logCatalogFailure(sourceURL, errRead)
			continue
		}
		if errClose != nil {
			log.Debugf("Codex client models response close failed for %s: %v", sourceURL, errClose)
			continue
		}
		if err := ValidateCodexClientModelsJSON(data); err != nil {
			log.Warnf("Codex client models validate failed from %s: %v", sourceURL, err)
			continue
		}
		return data, sourceURL
	}
	return nil, ""
}
