package optimizer

import (
	"context"
	"errors"
	"testing"

	"nudgebee/runbook/internal/model"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

func recsFor(ids ...uuid.UUID) []model.RecommendationWithResource {
	recs := make([]model.RecommendationWithResource, 0, len(ids))
	for _, id := range ids {
		recs = append(recs, model.RecommendationWithResource{Recommendation: model.Recommendation{ID: id}})
	}
	return recs
}

func TestDropSettledInPlace_RemovesOnlySettledRecommendations(t *testing.T) {
	ctx := context.Background()
	settled, open := uuid.New(), uuid.New()
	ao := &model.AutoOptimize{ID: uuid.New(), Category: "vertical_rightsize", Status: model.AutoOptimizeStatusActive, Rule: map[string]any{"in_place": true}}

	repo := new(MockOptimizerRepository)
	repo.On("GetRecommendationsSettledInPlace", ctx, ao.ID, ao.PlanFingerprint(), []uuid.UUID{settled, open}).
		Return(map[uuid.UUID]struct{}{settled: {}}, nil)
	svc := &optimizerService{dao: repo}

	got := svc.dropSettledInPlace(ctx, ao, recsFor(settled, open))

	if assert.Len(t, got, 1) {
		assert.Equal(t, open, got[0].ID)
	}
}

func TestDropSettledInPlace_LookupFailureKeepsEveryRecommendation(t *testing.T) {
	ctx := context.Background()
	ao := &model.AutoOptimize{ID: uuid.New(), Category: "vertical_rightsize", Status: model.AutoOptimizeStatusActive}

	repo := new(MockOptimizerRepository)
	repo.On("GetRecommendationsSettledInPlace", ctx, ao.ID, mock.Anything, mock.Anything).Return(nil, errors.New("db down"))
	svc := &optimizerService{dao: repo}

	assert.Len(t, svc.dropSettledInPlace(ctx, ao, recsFor(uuid.New(), uuid.New())), 2)
}

func TestDropSettledInPlace_DoesNotApply(t *testing.T) {
	cases := []struct {
		name string
		ao   model.AutoOptimize
	}{
		{"a Dry Run reports on every workload", model.AutoOptimize{Category: "vertical_rightsize", Status: model.AutoOptimizeStatusDryrun}},
		{"other categories never resize in place", model.AutoOptimize{Category: "pvc_rightsize", Status: model.AutoOptimizeStatusActive}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := new(MockOptimizerRepository)
			svc := &optimizerService{dao: repo}

			assert.Len(t, svc.dropSettledInPlace(context.Background(), &c.ao, recsFor(uuid.New())), 1)
			repo.AssertNotCalled(t, "GetRecommendationsSettledInPlace", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}
