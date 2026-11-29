package httpapi

import (
	"net/http"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
)

// Standing lead work queues (ADR 0070). All queue responses carry decrypted
// item prompts and therefore set Cache-Control: no-store.

func (s *Server) registerWorkQueueRoutes() {
	s.mux.HandleFunc("GET /threads/{threadId}/work-queue", s.threadWorkQueue)
	s.mux.HandleFunc("PATCH /threads/{threadId}/work-queue", s.threadWorkQueue)
	s.mux.HandleFunc("POST /threads/{threadId}/work-queue/items", s.addWorkQueueItem)
	s.mux.HandleFunc("PATCH /threads/{threadId}/work-queue/items/{itemId}", s.updateWorkQueueItem)
	s.mux.HandleFunc("POST /threads/{threadId}/work-queue/reorder", s.reorderWorkQueue)
}

func (s *Server) threadWorkQueue(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	threadID := domain.ThreadID(request.PathValue("threadId"))
	if request.Method == http.MethodPatch {
		var input app.WorkQueueUpdateInput
		if !decode(writer, request, &input) {
			return
		}
		result, err := s.service.UpdateWorkQueue(request.Context(), threadID, input, request.Header.Get("Idempotency-Key"))
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
		return
	}
	result, err := s.service.GetWorkQueue(request.Context(), threadID)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, result)
}

func (s *Server) addWorkQueueItem(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	threadID := domain.ThreadID(request.PathValue("threadId"))
	var input app.WorkQueueItemInput
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.AddWorkQueueItem(request.Context(), threadID, input, request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusCreated, result)
}

func (s *Server) updateWorkQueueItem(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	threadID := domain.ThreadID(request.PathValue("threadId"))
	itemID := domain.WorkQueueItemID(request.PathValue("itemId"))
	var input app.WorkQueueItemUpdateInput
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.UpdateWorkQueueItem(request.Context(), threadID, itemID, input, request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, result)
}

func (s *Server) reorderWorkQueue(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	threadID := domain.ThreadID(request.PathValue("threadId"))
	var input app.WorkQueueReorderInput
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.ReorderWorkQueue(request.Context(), threadID, input, request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, result)
}
