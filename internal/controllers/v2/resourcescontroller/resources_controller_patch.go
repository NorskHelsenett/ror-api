package resourcescontroller

import (
	"errors"
	"maps"
	"net/http"

	"github.com/NorskHelsenett/ror-api/internal/apiservices/resourcesv2service"
	"github.com/NorskHelsenett/ror-api/internal/helpers/responsehelper"
	"github.com/NorskHelsenett/ror-api/internal/models/responses"

	"github.com/NorskHelsenett/ror-api/pkg/helpers/gincontext"
	"github.com/NorskHelsenett/ror/pkg/rlog"
	"github.com/NorskHelsenett/ror/pkg/rorresources"
	"github.com/NorskHelsenett/ror/pkg/telemetry/rortracer"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
)

// PatchResource a resource by uid. The body is a rorresources.ResourcePatch: it
// carries the uid, kind and apiVersion of the resource, and only the fields it
// sets are changed. Fields set to null are cleared; fields left out are untouched.
//
//	@Summary	Patch resource by uid
//	@Schemes
//	@Description	Partially update a resource
//	@Tags			resources
//	@Accept			application/json
//	@Produce		application/json
//	@Param			uid		path		string	true	"UID"
//	@Param			patch	body		rorresources.ResourcePatchSet	true	"Partial resource fields to update"
//	@Success		200		{object}	rorresources.ResourceUpdateResults
//	@Failure		400		{object}	responses.Cluster
//	@Failure		403		{string}	Forbidden
//	@Failure		401		{object}	rorerror.ErrorData
//	@Failure		404		{string}	Not	Found
//	@Failure		500		{string}	Failure	message
//	@Router			/v2/resources [patch]
//	@Security		ApiKey || AccessToken
func PatchResource() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := gincontext.GetRorContextFromGinContext(c)
		defer cancel()

		ctx, span := rortracer.StartSpan(ctx, "v2.resourcescontroller.PatchResource")
		defer span.End()

		var updates rorresources.ResourcePatchSet
		if err := c.BindJSON(&updates); err != nil {
			rortracer.SpanError(span, err, "failed to bind JSON")
			c.JSON(http.StatusBadRequest, responses.Cluster{
				Status:  http.StatusBadRequest,
				Message: "error",
				Data:    map[string]any{"data": err.Error()},
			})
			return
		}

		if validationErr := validate.Struct(&updates); validationErr != nil {
			_ = rortracer.SpanError(span, validationErr, "validation failed")
			rlog.Error("validation failed", validationErr)
			responsehelper.ErrorResponse(c, http.StatusBadRequest, validationErr)
			return
		}
		span.AddEvent("request validated")

		span.SetAttributes(attribute.Int("resources.count", len(updates.Resources)))

		returnChannel := make(chan rorresources.ResourceUpdateResults, len(updates.Resources))

		result := rorresources.ResourceUpdateResults{}
		result.Results = make(map[string]rorresources.ResourceUpdateResult, len(updates.Resources))

		span.AddEvent("processing started")
		for _, resource := range updates.Resources {
			go func(res *rorresources.ResourcePatch, returnChan chan rorresources.ResourceUpdateResults) {
				returnChannel <- resourcesv2service.PatchResource(ctx, res.GetUID(), res)
			}(resource, returnChannel)
		}

		for i := 0; i < len(updates.Resources); i++ {
			response := <-returnChannel
			maps.Copy(result.Results, response.Results)
		}
		span.AddEvent("processing complete")

		resourcesProcessed.Add(float64(len(updates.Resources)))
		resourcesRequests.Inc()

		rortracer.SpanOk(span)
		c.JSON(http.StatusOK, result)
	}
}

// PatchResourceByUID a resource by uid.
// It carries the uid, kind and apiVersion of the resource, and only the fields it
// sets are changed. Fields set to null are cleared; fields left out are untouched.
//
//	@Summary	Patch resource by uid
//	@Schemes
//	@Description	Partially update a resource
//	@Tags			resources
//	@Accept			application/json
//	@Produce		application/json
//	@Param			uid		path		string	true	"UID"
//	@Param			patch	body		rorresources.ResourcePatch	true	"Partial resource fields to update"
//	@Success		200		{object}	rorresources.ResourceUpdateResults
//	@Failure		400		{object}	responses.Cluster
//	@Failure		403		{string}	Forbidden
//	@Failure		401		{object}	rorerror.ErrorData
//	@Failure		404		{string}	Not	Found
//	@Failure		500		{string}	Failure	message
//	@Router			/v2/resources/uid/{uid} [patch]
//	@Security		ApiKey || AccessToken
func PatchResourceByUID() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := gincontext.GetRorContextFromGinContext(c)
		defer cancel()

		ctx, span := rortracer.StartSpan(ctx, "v2.resourcescontroller.PatchResources")
		defer span.End()

		uid := c.Param("uid")
		span.SetAttributes(attribute.String("resource.uid", uid))

		if uid == "" {
			rortracer.SpanErrorf(span, "missing uid")
			c.JSON(http.StatusBadRequest, responses.Cluster{
				Status:  http.StatusBadRequest,
				Message: "error",
				Data:    map[string]any{"data": "uid is required"},
			})
			return
		}

		var update rorresources.ResourcePatch
		if err := c.BindJSON(&update); err != nil {
			rortracer.SpanError(span, err, "failed to bind JSON")
			c.JSON(http.StatusBadRequest, responses.Cluster{
				Status:  http.StatusBadRequest,
				Message: "error",
				Data:    map[string]any{"data": err.Error()},
			})
			return
		}

		//use the validator library to validate required fields
		if validationErr := validate.Struct(&update); validationErr != nil {
			_ = rortracer.SpanError(span, validationErr, "validation failed")
			rlog.Error("validation failed", validationErr)
			responsehelper.ErrorResponse(c, http.StatusBadRequest, validationErr)
			return
		}
		span.AddEvent("request validated")

		if update.GetUID() != uid {
			rortracer.SpanErrorf(span, "uid mismatch")
			responsehelper.ErrorResponse(c, http.StatusBadRequest, errors.New("resource uid must match path uid"))
			return
		}

		result := resourcesv2service.PatchResource(ctx, uid, &update)

		status := http.StatusOK
		if r, ok := result.Results[uid]; ok {
			status = r.Status
		}

		span.AddEvent("resource updated")
		rortracer.SpanOk(span)
		c.JSON(status, result)
	}
}
