package restapi

import (
	"context"
	"net/http"

	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/reference"
)

// respondWithReferences answers a request whose response has a references section:
//
//   - parse reads the request. If it is bad, parse sends a 400 and returns false.
//   - ask answers the question. If there is no answer, the response is a 404.
//   - wrap puts the answer and its references in a response.
//
// It has no options. An endpoint that doesn't fit should call buildReferences and
// sendResponse itself.
func respondWithReferences[Q, T any](
	api *RestAPI, w http.ResponseWriter, r *http.Request,
	parse func(http.ResponseWriter, *http.Request) (Q, bool),
	ask func(context.Context, Q) (*reference.Described[T], error),
	wrap func(body any, references *models.ReferencesModel) models.ResponseModel,
) {
	question, ok := parse(w, r)
	if !ok {
		return
	}
	answer, err := ask(r.Context(), question)
	if err != nil {
		api.lookupErrorResponse(w, r, err)
		return
	}
	references, err := api.buildReferences(r, answer.Mentions)
	if err != nil {
		api.lookupErrorResponse(w, r, err)
		return
	}
	api.sendResponse(w, r, wrap(answer.Body, references))
}

// buildReferences loads the details of what a response mentions. The result is
// empty if the client asked for no references. The handler must already have
// rejected a bad includeReferences, along with any other bad parameters.
func (api *RestAPI) buildReferences(r *http.Request, mentions *reference.Mentions) (*models.ReferencesModel, error) {
	if include, _ := ShouldIncludeReferences(r, nil); !include {
		return models.NewEmptyReferences(), nil
	}
	return api.references().Build(r.Context(), mentions)
}

// entryResponse wraps a single entry, for respondWithReferences.
func (api *RestAPI) entryResponse(entry any, references *models.ReferencesModel) models.ResponseModel {
	return models.NewEntryResponse(entry, *references, api.Clock)
}
