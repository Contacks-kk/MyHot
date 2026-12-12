package httpapi

import (
	"aihot/backend-go/internal/jobs"
	"errors"
	"net/http"
	"strconv"
)

/** modelHealth reports private usage and the current circuit state. */
func (s *Server) modelHealth(w http.ResponseWriter, r *http.Request, u userContext) {
	result, err := s.Recovery.ModelHealth(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "模型状态暂不可用")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

/** hotRecovery lists a page of failed and waiting personal jobs. */
func (s *Server) hotRecovery(w http.ResponseWriter, r *http.Request, u userContext) {
	page := 1
	if raw := r.URL.Query().Get("page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100000 {
			writeError(w, http.StatusBadRequest, "页码无效")
			return
		}
		page = n
	}
	result, err := s.Recovery.Recovery(r.Context(), u.ID, page)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "恢复记录暂不可用")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

/** submitRecovery accepts only server-issued task identifiers and a confirmed configuration version. */
func (s *Server) submitRecovery(w http.ResponseWriter, r *http.Request, u userContext) {
	var input struct {
		IDs     []int64 `json:"taskIds"`
		Version int     `json:"modelVersion"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if len(input.IDs) < 1 || len(input.IDs) > 25 || input.Version < 1 {
		writeError(w, http.StatusBadRequest, "请选择 1 至 25 个任务并确认当前模型")
		return
	}
	result, err := s.Recovery.Recover(r.Context(), u.ID, input.IDs, input.Version)
	switch {
	case errors.Is(err, jobs.ErrModelChanged):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, jobs.ErrRecoveryDisabled):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "恢复任务暂时无法提交")
	default:
		writeJSON(w, http.StatusAccepted, result)
	}
}

/** recoveryProgress returns aggregate outcomes for an owned group. */
func (s *Server) recoveryProgress(w http.ResponseWriter, r *http.Request, u userContext) {
	id, err := strconv.ParseInt(r.PathValue("jobId"), 10, 64)
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "任务编号无效")
		return
	}
	result, err := s.Recovery.RecoveryProgress(r.Context(), u.ID, id)
	switch {
	case errors.Is(err, jobs.ErrRecoveryMissing):
		writeError(w, http.StatusNotFound, err.Error())
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "恢复进度暂不可用")
	default:
		writeJSON(w, http.StatusOK, result)
	}
}
