package handler

import "net/http"

// errorDetail is the body of every error response:
// {"error": {"code": 404, "description": "Not Found", "reason": "..."}}.
// code repeats the HTTP status, description is its standard text, reason says
// what went wrong in this request.
type errorDetail struct {
	Code        int    `json:"code"`
	Description string `json:"description"`
	Reason      string `json:"reason"`
}

type errorResponse struct {
	Error errorDetail `json:"error"`
}

func newErrorDetail(status int, reason string) errorDetail {
	return errorDetail{Code: status, Description: http.StatusText(status), Reason: reason}
}

func writeError(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, errorResponse{Error: newErrorDetail(status, reason)})
}
