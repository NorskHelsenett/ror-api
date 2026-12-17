package resourcesv2service

import (
	"context"
	"net/http"

	"github.com/NorskHelsenett/ror-api/internal/acl/aclservice"
	"github.com/NorskHelsenett/ror/pkg/models/aclmodels"
	"github.com/NorskHelsenett/ror/pkg/rlog"
	"github.com/NorskHelsenett/ror/pkg/rorresources"
	"github.com/NorskHelsenett/ror/pkg/rorresources/rortypes"
	"github.com/NorskHelsenett/ror/pkg/telemetry/rortracer"
	"go.opentelemetry.io/otel/attribute"
)

// PatchResource applies a partial update to an existing resource. The stored
// resource is read, the patch is applied to it and the result is written back,
// so only the fields present in the patch change. The resource must already
// exist.
func PatchResource(ctx context.Context, uid string, partial *rorresources.ResourcePatch) rorresources.ResourceUpdateResults {
	ctx, span := rortracer.StartSpan(ctx, "v2.resourcesv2service.PatchResource")
	defer span.End()
	span.SetAttributes(attribute.String("resource.uid", uid))

	if err := partial.Validate(); err != nil {
		_ = rortracer.SpanError(span, err, "invalid patch")
		return patchResult(uid, http.StatusBadRequest, "400: "+err.Error())
	}
	if partial.UID != "" {
		if partial.UID != uid {
			_ = rortracer.SpanErrorf(span, "patch uid does not match path uid")
			return patchResult(uid, http.StatusBadRequest, "400: Patch uid does not match the requested uid")
		}
	}

	// Fetch existing resource to verify existence and perform access check
	existing, err := GetResourceByUID(ctx, uid)
	if err != nil {
		rlog.Errorc(ctx, "Failed to get resource before patch", err)
		rortracer.SpanError(span, err, "failed to get resource before patch")
		return rorresources.ResourceUpdateResults{
			Results: map[string]rorresources.ResourceUpdateResult{
				uid: {
					Status:  http.StatusInternalServerError,
					Message: "500: Could not get resource",
				},
			},
		}
	}
	if existing == nil || len(existing.Resources) == 0 {
		_ = rortracer.SpanErrorf(span, "resource not found")
		return rorresources.ResourceUpdateResults{
			Results: map[string]rorresources.ResourceUpdateResult{
				uid: {
					Status:  http.StatusNotFound,
					Message: "404: Resource not found",
				},
			},
		}
	}
	resource := existing.Resources[0]

	accessAllowed, accessErr := aclservice.HasAccess(ctx, resource.GetRorMeta().Ownerref.Scope, resource.GetRorMeta().Ownerref.Subject, aclmodels.CapRor.WithVerb(aclmodels.VerbUpdate))
	if accessErr != nil || !accessAllowed {
		_ = rortracer.SpanErrorf(span, "access denied")
		return rorresources.ResourceUpdateResults{
			Results: map[string]rorresources.ResourceUpdateResult{
				uid: {
					Status:  http.StatusForbidden,
					Message: "403: No access",
				},
			},
		}
	}

	// Protected kinds (e.g. Config) require an additional per-kind write capability.
	protectedAllowed, protectedErr := hasProtectedKindWriteAccess(ctx, resource.GetKind(), resource.GetRorMeta().Ownerref)
	if protectedErr != nil || !protectedAllowed {
		_ = rortracer.SpanErrorf(span, "access denied for protected kind %s", resource.GetKind())
		return rorresources.ResourceUpdateResults{
			Results: map[string]rorresources.ResourceUpdateResult{
				uid: {
					Status:  http.StatusForbidden,
					Message: "403: No access",
				},
			},
		}
	}

	patched, err := partial.Apply(resource)
	if err != nil {
		_ = rortracer.SpanError(span, err, "could not apply patch")
		return patchResult(uid, http.StatusBadRequest, "400: "+err.Error())
	}

	if patched.GetRorMeta().Ownerref != resource.GetRorMeta().Ownerref {
		normalizeOwnerref(ctx, patched)
		allowed, accessErr := aclservice.HasAccess(ctx, patched.GetRorMeta().Ownerref.Scope, patched.GetRorMeta().Ownerref.Subject, aclmodels.CapRor.WithVerb(aclmodels.VerbUpdate))
		if accessErr != nil || !allowed {
			_ = rortracer.SpanErrorf(span, "access denied for patched ownerref")
			return patchResult(uid, http.StatusForbidden, "403: No access")
		}
		protectedAllowed, protectedErr := hasProtectedKindWriteAccess(ctx, patched.GetKind(), patched.GetRorMeta().Ownerref)
		if protectedErr != nil || !protectedAllowed {
			_ = rortracer.SpanErrorf(span, "access denied for protected kind %s on patched ownerref", patched.GetKind())
			return patchResult(uid, http.StatusForbidden, "403: No access")
		}
	}

	if err := patched.ApplyInputFilter(); err != nil {
		_ = rortracer.SpanError(span, err, "could not apply input filter")
		return patchResult(uid, http.StatusBadRequest, "400: Could not apply filter to resource")
	}
	patched.GenRorHash()

	databaseHelpers := newResourceDB(getMongoConnection())
	mongoCtx, cancel := context.WithTimeout(ctx, setTimeout)
	defer cancel()
	if err := databaseHelpers.Set(mongoCtx, patched); err != nil {
		rlog.Errorc(ctx, "Failed to patch resource", err)
		rortracer.SpanError(span, err, "failed to patch resource")
		return patchResult(uid, http.StatusInternalServerError, "500: Could not patch resource")
	}

	if err := sendToMessageBus(ctx, patched, rortypes.K8sActionUpdate); err != nil {
		rlog.Errorc(ctx, "Failed to send message to bus", err)
		rortracer.SpanError(span, err, "failed to send message to bus")
	}

	rortracer.SpanOk(span)
	return patchResult(uid, http.StatusOK, "200: Resource patched")
}

func patchResult(uid string, status int, message string) rorresources.ResourceUpdateResults {
	return rorresources.ResourceUpdateResults{
		Results: map[string]rorresources.ResourceUpdateResult{
			uid: {Status: status, Message: message},
		},
	}
}
