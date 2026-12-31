package trae

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/url"
	"strings"

	"work2api/internal/core/provider"
	"work2api/internal/streamwatch"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

func (r *Runtime) uploadAgentImage(ctx context.Context, a *auth.Auth, src string) (string, error) {
	header, encoded, _ := strings.Cut(src, ",")
	mime, opts, _ := strings.Cut(strings.ToLower(header), ";")
	mime = strings.TrimPrefix(mime, "data:")
	if mime == "image/jpg" {
		mime = "image/jpeg"
	}
	ext := map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/webp": "webp", "image/gif": "gif"}[mime]
	if !strings.HasPrefix(header, "data:") || ext == "" || !strings.HasSuffix(opts, "base64") || encoded == "" {
		return "", provider.NewAPIError(400, "Trae 当前需要内嵌的 PNG、JPEG、WebP 或 GIF 图片", "invalid_image")
	}
	image, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(image) == 0 {
		return "", provider.NewAPIError(400, "Trae 图片编码无效", "invalid_image")
	}
	up := r.client(ctx)
	client := up.HTTP
	base := agentHost
	if a.UsesEnterpriseConsole() {
		base = up.EnterpriseHost
	}
	failure := provider.NewAPIError(502, "Trae 图片上传失败，未提交模型请求", "image_upload_failed")
	ask := func(path string, body map[string]any) (map[string]any, error) {
		req, err := http.NewRequestWithContext(ctx, "POST", base+"/api/ide/v1/"+path, strings.NewReader(taskJSON(body)))
		if err != nil {
			return nil, err
		}
		upstream.SOLOHeaders(req, a, false)
		res, err := client.Do(req)
		if err != nil {
			return nil, failure
		}
		defer res.Body.Close()
		raw, err := streamwatch.ReadBody(ctx, res.Body, 1<<20)
		if err != nil || res.StatusCode/100 != 2 {
			return nil, failure
		}
		var out map[string]any
		if json.Unmarshal(raw, &out) != nil {
			return nil, failure
		}
		if code := upstream.BusinessCode(raw); code != 0 && code != 200 {
			return nil, failure
		}
		for _, key := range []string{"Result", "result", "data"} {
			if nested := asBillingMap(out[key]); nested != nil {
				for k, v := range nested {
					out[k] = v
				}
			}
		}
		return out, nil
	}
	to, err := ask("get_resource_upload_url", map[string]any{"targets": []string{conversationID("") + "." + ext}, "biz_type": "image"})
	if err != nil {
		return "", err
	}
	stores := taskList(to["store_infos"])
	host := text(to["upload_hosts"])
	if list := taskList(to["upload_hosts"]); len(list) > 0 {
		host = text(list[0])
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "https://"), "/")
	if len(stores) == 0 || !strings.HasSuffix(host, ".bytedancevod.com") || strings.ContainsAny(host, "/@:#?\\") {
		return "", failure
	}
	store := asBillingMap(stores[0])
	uri := text(store["store_uri"])
	if uri == "" || text(store["auth"]) == "" {
		return "", failure
	}
	target := url.URL{Scheme: "https", Host: host, Path: "/" + strings.TrimPrefix(uri, "/")}
	put, err := http.NewRequestWithContext(ctx, "PUT", target.String(), bytes.NewReader(image))
	if err != nil {
		return "", failure
	}
	put.Header.Set("Content-Type", mime)
	put.Header.Set("Content-CRC32", fmt.Sprintf("%08x", crc32.ChecksumIEEE(image)))
	put.Header.Set("Authorization", text(store["auth"]))
	res, err := client.Do(put)
	if err != nil {
		return "", failure
	}
	res.Body.Close()
	if res.StatusCode/100 != 2 {
		return "", failure
	}
	done, _ := ask("commit_resource_upload_result", map[string]any{"oids": []string{uri}, "success_oids": []string{uri}, "session_key": to["session_key"], "biz_type": "image"})
	if err := ctx.Err(); err != nil {
		return "", err
	}
	for _, obj := range []any{done, to} {
		if id := imageResourceID(obj); id != "" {
			return id, nil
		}
	}
	return uri, nil
}

func imageResourceID(value any) string {
	switch x := value.(type) {
	case map[string]any:
		if id := text(x["override_resource_id"]); id != "" {
			return id
		}
		for _, child := range x {
			if id := imageResourceID(child); id != "" {
				return id
			}
		}
	case []any:
		for _, child := range x {
			if id := imageResourceID(child); id != "" {
				return id
			}
		}
	}
	return ""
}
