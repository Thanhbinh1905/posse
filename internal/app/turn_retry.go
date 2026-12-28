package app

import (
	"cmp"
	"context"
	"net/http"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

const turnRetryLimit = 5

// continueFailedTurns prompts each agent whose turn died on a provider error,
// once its API answers.
func (s *Service) continueFailedTurns(ctx context.Context, db *store.DB, project store.Project) error {
	turns, err := db.FailedTurns(ctx, project.ID)
	if err != nil {
		return err
	}
	answers := map[string]bool{}
	for _, turn := range turns {
		if turn.Retries >= turnRetryLimit || time.Since(time.UnixMilli(turn.FailedAt)) < time.Minute<<turn.Retries {
			continue
		}
		url := cmp.Or(turn.URL, "https://api.anthropic.com")
		if _, checked := answers[url]; !checked {
			answers[url] = apiAnswers(ctx, url)
		}
		if !answers[url] {
			continue
		}
		text := "Your last turn ended on a provider error (" + turn.Error + "). The API answers again. Continue the work where it stopped."
		if turn.TaskID == 0 {
			_, err = db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "recovery", Summary: text, DataJSON: "{}"})
		} else {
			_, err = db.QueueMessage(ctx, turn.TaskID, text, true)
		}
		if err == nil {
			err = db.RecordHarnessEvent(ctx, "posse", "turn_retry", "", project.Name, turn.Task, "", "{}")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// apiAnswers takes any HTTP response as an answer: only a lost connection is an error.
func apiAnswers(ctx context.Context, url string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false
	}
	response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
	if err != nil {
		return false
	}
	response.Body.Close()
	return true
}
