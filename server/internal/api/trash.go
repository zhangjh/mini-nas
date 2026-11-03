package api

import (
	"encoding/json"
	"net/http"

	"github.com/zhangjh/mini-nas/server/internal/model"
	"github.com/zhangjh/mini-nas/server/internal/service"
)

// TrashHandler 暴露回收站的查询、恢复与清空接口。
//
// 回收站按挂载点分散存放（同挂载点内 rename 才能秒移），所以这里不接收
// 任何路径参数，一律用 List 返回的条目 ID 定位，避免构造路径越界。
type TrashHandler struct {
	svc *service.TrashService
}

func NewTrashHandler(svc *service.TrashService) *TrashHandler {
	return &TrashHandler{svc: svc}
}

func (h *TrashHandler) List(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.List()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, model.APIResponse{OK: false, Error: err.Error()})
		return
	}
	var total int64
	for _, it := range items {
		total += it.Size
	}
	writeJSON(w, http.StatusOK, model.APIResponse{OK: true, Data: map[string]any{
		"items":      items,
		"count":      len(items),
		"total_size": total,
	}})
}

func (h *TrashHandler) Restore(w http.ResponseWriter, r *http.Request) {
	ids, ok := readTrashIDs(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{OK: true, Data: h.svc.Restore(ids)})
}

func (h *TrashHandler) Purge(w http.ResponseWriter, r *http.Request) {
	ids, ok := readTrashIDs(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{OK: true, Data: h.svc.Purge(ids)})
}

func (h *TrashHandler) Empty(w http.ResponseWriter, r *http.Request) {
	count, freed, err := h.svc.Empty()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, model.APIResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{OK: true, Data: map[string]any{
		"count":       count,
		"freed_bytes": freed,
	}})
}

func readTrashIDs(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "invalid request body"})
		return nil, false
	}
	if len(req.IDs) == 0 {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "未选择任何条目"})
		return nil, false
	}
	return req.IDs, true
}
