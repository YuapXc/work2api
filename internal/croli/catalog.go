package croli

import (
	"encoding/json"
	"errors"
	"strings"

	"work2api/internal/core/provider"
)

// imageOnlyPrefixes 是上游 /v1/models 中只服务图像接口的模型。它们与
// chat/messages/responses 不兼容，列进目录只会让客户端拿到 404，故排除。
var imageOnlyPrefixes = []string{"bytedance-seed/seedream", "seedream", "dall-e", "gpt-image", "flux", "midjourney", "sora"}

type catalogEntry struct {
	ID                     string   `json:"id"`
	Object                 string   `json:"object"`
	OwnedBy                string   `json:"owned_by"`
	SupportedEndpointTypes []string `json:"supported_endpoint_types"`
}

type catalogDocument struct {
	Data []catalogEntry `json:"data"`
}

func parseCatalog(raw []byte, uid string) ([]provider.CatalogModel, error) {
	var document catalogDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, errors.New("Croli 模型目录不是预期结构")
	}
	if document.Data == nil {
		return nil, errors.New("Croli 模型目录缺少 data 数组")
	}
	models := make([]provider.CatalogModel, 0, len(document.Data))
	for _, entry := range document.Data {
		id := strings.TrimSpace(entry.ID)
		if id == "" || imageOnly(id) {
			continue
		}
		models = append(models, provider.CatalogModel{
			ID:         runtimePrefix + id,
			Name:       id,
			Modalities: []string{"text"},
			Extra: map[string]any{
				// 同一个上游同时提供 chat、messages 与 responses，路由以 chat
				// 作为声明协议；实际请求按客户端协议直连对应端点。
				"native_protocol": "chat",
				"account_uids":    []string{uid},
				"pricing_known":   false,
				"free":            false,
			},
		})
	}
	return sortedModels(models), nil
}

func imageOnly(id string) bool {
	lower := strings.ToLower(id)
	for _, prefix := range imageOnlyPrefixes {
		if strings.Contains(lower, prefix) {
			return true
		}
	}
	return false
}
