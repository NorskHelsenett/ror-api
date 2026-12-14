package resourcesv2service

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/NorskHelsenett/ror/pkg/clients/mongodb"
	"github.com/NorskHelsenett/ror/pkg/clients/rabbitmqclient"
	"github.com/NorskHelsenett/ror/pkg/models/aclmodels/aclscope"
	"github.com/NorskHelsenett/ror/pkg/models/aclmodels/rorresourceowner"
	"github.com/NorskHelsenett/ror/pkg/rorresources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NorskHelsenett/ror-api/internal/apiconnections"
)

type recordingDB struct {
	stubResourceDB
	stored []*rorresources.Resource
}

func (d *recordingDB) Set(_ context.Context, resource *rorresources.Resource) error {
	d.stored = append(d.stored, resource)
	return nil
}

type recordingBus struct {
	rabbitmqclient.RabbitMQConnection
	sent []any
}

func (b *recordingBus) SendMessage(_ context.Context, message any, _ string, _ map[string]any) error {
	b.sent = append(b.sent, message)
	return nil
}

// useResourceDB serves existing from the database lookup and records what is
// stored. A nil existing simulates a missing resource.
func useResourceDB(t *testing.T, existing *rorresources.Resource, getErr error) (*recordingDB, *recordingBus) {
	t.Helper()
	db := &recordingDB{
		getFn: func(context.Context, *rorresources.ResourceQuery) (*rorresources.ResourceSet, error) {
			if getErr != nil || existing == nil {
				return nil, getErr
			}
			return &rorresources.ResourceSet{Resources: []*rorresources.Resource{existing}}, nil
		},
	}
	bus := &recordingBus{}

	origDB, origBus := newResourceDB, apiconnections.RabbitMQConnection
	newResourceDB = func(*mongodb.MongodbCon) ResourceDBProvider { return db }
	apiconnections.RabbitMQConnection = bus
	t.Cleanup(func() { newResourceDB, apiconnections.RabbitMQConnection = origDB, origBus })
	return db, bus
}

func patchStatus(t *testing.T, result rorresources.ResourceUpdateResults, uid string) int {
	t.Helper()
	require.Contains(t, result.Results, uid)
	return result.Results[uid].Status
}

func TestPatchResource_ReturnsInternalServerErrorWhenGetResourceByUIDFails(t *testing.T) {
	db, _ := useResourceDB(t, nil, errors.New("boom"))

	result := PatchResource(testCtx(), "uid-1", makePatchResource("uid-1", "Pod", map[string]string{"a": "b"}, nil))

	assert.Equal(t, http.StatusInternalServerError, patchStatus(t, result, "uid-1"))
	assert.Empty(t, db.stored)
}

func TestPatchResource_ReturnsNotFoundForMissingResource(t *testing.T) {
	db, _ := useResourceDB(t, nil, nil)

	result := PatchResource(testCtx(), "uid-1", makePatchResource("uid-1", "Pod", map[string]string{"a": "b"}, nil))

	assert.Equal(t, http.StatusNotFound, patchStatus(t, result, "uid-1"))
	assert.Empty(t, db.stored)
}

func TestPatchResource_RejectsInvalidPatches(t *testing.T) {
	existing := makePodResource("uid-1", nil, nil, "Pending")
	tests := map[string]*rorresources.ResourcePatch{
		"uid differs from path": makePatchResource("uid-2", "Pod", map[string]string{"a": "b"}, nil),
		"empty patch":           makePatchResource("uid-1", "Pod", nil, nil),
		"kind differs":          makePatchResource("uid-1", "Deployment", map[string]string{"a": "b"}, nil),
	}
	// makePatchResource always patches the ownerref, so strip it for the empty case.
	tests["empty patch"].RorMeta.Unset()

	for name, patch := range tests {
		t.Run(name, func(t *testing.T) {
			db, bus := useResourceDB(t, existing, nil)

			result := PatchResource(testCtx(), "uid-1", patch)

			assert.Equal(t, http.StatusBadRequest, patchStatus(t, result, "uid-1"))
			assert.Empty(t, db.stored)
			assert.Empty(t, bus.sent)
		})
	}
}

func TestPatchResource_StoresAndPublishesThePatchedResource(t *testing.T) {
	existing := makePodResource("uid-1", map[string]string{"keep": "me", "drop": "me"}, nil, "Pending")
	db, bus := useResourceDB(t, existing, nil)

	patch := makePatchResource("uid-1", "Pod", map[string]string{"added": "yes"}, nil)
	patch.RorMeta.Unset()
	patch.RemoveLabel("drop")

	result := PatchResource(testCtx(), "uid-1", patch)

	require.Equal(t, http.StatusOK, patchStatus(t, result, "uid-1"))
	require.Len(t, db.stored, 1)
	stored := db.stored[0]
	assert.Equal(t, map[string]string{"keep": "me", "added": "yes"}, stored.Metadata.Labels)
	assert.Equal(t, "Pending", stored.PodResource.Status.Phase, "untouched fields survive")
	assert.NotEqual(t, "testhash123", stored.RorMeta.Hash, "hash is regenerated")
	assert.Equal(t, map[string]string{"keep": "me", "drop": "me"}, existing.Metadata.Labels, "the stored copy is not mutated")
	assert.Len(t, bus.sent, 1)
}

func TestPatchResource_ForbidsMovingTheResourceToAnotherOwner(t *testing.T) {
	existing := makePodResource("uid-1", nil, nil, "Pending")
	db, bus := useResourceDB(t, existing, nil)

	patch := makePatchResource("uid-1", "Pod", map[string]string{"a": "b"}, nil)
	patch.SetOwnerref(rorresourceowner.RorResourceOwnerReference{
		Scope:   aclscope.ScopeCluster,
		Subject: "someone-elses-cluster",
	})

	result := PatchResource(testCtx(), "uid-1", patch)

	assert.Equal(t, http.StatusForbidden, patchStatus(t, result, "uid-1"))
	assert.Empty(t, db.stored)
	assert.Empty(t, bus.sent)
}
