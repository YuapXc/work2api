package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"strings"

	"work2api/internal/jsonutil"
)

type NamespaceName struct{ Namespace, Name string }

type toolGroup struct {
	parent                                        *toolGroup
	name, path, alias, label, guidance, reference string
	prefix                                        hash.Cloner
}

func (g *toolGroup) flatName(name string) string {
	if g.prefix != nil {
		if h, err := g.prefix.Clone(); err == nil {
			h.Write([]byte(name))
			return "ns_" + hex.EncodeToString(h.Sum(nil)[:16])
		}
	}
	sum := sha256.Sum256([]byte(g.path + "\x00" + name))
	return "ns_" + hex.EncodeToString(sum[:16])
}

func (g *toolGroup) describe(b *strings.Builder, flat string) int {
	original := 0
	if g.parent != nil {
		original = g.parent.describe(b, flat)
	}
	if g.reference == "" {
		g.reference = flat
	}
	if g.reference == flat {
		original += len(g.guidance)
	}
	if len(g.guidance) > 512 {
		if g.reference != flat {
			b.WriteString("Shared namespace instructions: see ")
			b.WriteString(g.reference)
			b.WriteString(".\n")
			return original
		}
		b.WriteString("Shared instructions for this namespace:\n")
	}
	b.WriteString(g.guidance)
	b.WriteByte('\n')
	return original
}

// PrepareClientTools lowers request-local identities without mutating history.
func PrepareClientTools(body map[string]any) (map[string]any, map[string]bool, map[string]NamespaceName, error) {
	needsNamespace := false
	for _, raw := range jsonutil.SliceAt(body, "tools") {
		item, _ := raw.(map[string]any)
		needsNamespace = needsNamespace || jsonutil.StringAt(item, "type") == "namespace"
	}
	aliasMax := 0
	for _, raw := range jsonutil.SliceAt(body, "input") {
		item, _ := raw.(map[string]any)
		kind := jsonutil.StringAt(item, "type")
		if kind == "function_call" || kind == "custom_tool_call" {
			if jsonutil.StringAt(item, "namespace") != "" {
				needsNamespace = true
			} else {
				aliasMax = max(aliasMax, len(jsonutil.StringAt(item, "name")))
			}
		}
	}
	choice := jsonutil.MapAt(body, "tool_choice")
	needsNamespace = needsNamespace || jsonutil.StringAt(choice, "namespace") != "" || jsonutil.StringAt(choice, "type") == "namespace"
	if !needsNamespace {
		prepared, custom, err := PrepareCustomTools(body)
		return prepared, custom, nil, err
	}
	out := copyCustomMap(body)
	mapping := map[string]NamespaceName{}
	used := map[string]bool{}
	for _, raw := range jsonutil.SliceAt(body, "tools") {
		tool, _ := raw.(map[string]any)
		if jsonutil.StringAt(tool, "type") != "namespace" {
			used[jsonutil.FirstString(jsonutil.StringAt(tool, "name"), jsonutil.StringAt(tool, "function", "name"))] = true
		}
	}
	bind := func(g *toolGroup, name string) (string, error) {
		if strings.TrimSpace(name) == "" {
			return "", fmt.Errorf("namespace 工具必须指定名称")
		}
		flat := g.flatName(name)
		entry := NamespaceName{g.path, name}
		if used[flat] {
			return "", fmt.Errorf("namespace 工具与普通工具名称冲突")
		}
		if old, ok := mapping[flat]; ok && old != entry {
			return "", fmt.Errorf("namespace 工具名称冲突")
		}
		mapping[flat] = entry
		return flat, nil
	}
	tools := []any{}
	groups := map[string]*toolGroup{}
	members := map[string]*toolGroup{}
	aliases := map[string]string{}
	ambiguous := map[string]bool{}
	if jsonutil.StringAt(choice, "namespace") == "" && jsonutil.StringAt(choice, "type") != "namespace" {
		aliasMax = max(aliasMax, len(jsonutil.FirstString(jsonutil.StringAt(choice, "name"), jsonutil.StringAt(choice, "function", "name"))))
	}
	room := 16 << 20 // bound additional work from repeated path/description expansion
	var collect func(map[string]any, *toolGroup) error
	collect = func(tool map[string]any, parent *toolGroup) error {
		kind := jsonutil.StringAt(tool, "type")
		if kind == "namespace" {
			name := jsonutil.StringAt(tool, "name")
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("namespace 工具必须指定名称")
			}
			g := &toolGroup{parent: parent, name: name, path: name, alias: name, guidance: jsonutil.StringAt(tool, "description")}
			if parent != nil {
				room -= len(parent.path) + 2
				if room < 0 {
					return fmt.Errorf("namespace 嵌套路径展开超过上限")
				}
				g.path = parent.path + "__" + name
				g.alias = parent.alias + "::" + name
			}
			if old := groups[g.path]; old != nil && old.name != g.name {
				return fmt.Errorf("namespace 路径存在歧义")
			}
			g.label = g.path
			if len(g.path) > 1024 {
				g.label = strings.ToValidUTF8(g.path[:512]+"..."+g.path[len(g.path)-512:], "")
				g.prefix, _ = sha256.New().(hash.Cloner)
				if g.prefix != nil {
					g.prefix.Write([]byte(g.path))
					g.prefix.Write([]byte{0})
				}
			}
			groups[g.path] = g
			children := jsonutil.SliceAt(tool, "tools")
			if len(children) == 0 {
				children = jsonutil.SliceAt(tool, "children")
			}
			if len(children) == 0 {
				children = jsonutil.SliceAt(tool, "functions")
			}
			if len(children) == 0 {
				return fmt.Errorf("namespace 工具不能为空")
			}
			for _, raw := range children {
				child, ok := raw.(map[string]any)
				if !ok {
					return fmt.Errorf("namespace 子工具必须为对象")
				}
				if err := collect(child, g); err != nil {
					return err
				}
			}
			return nil
		}
		if parent == nil {
			tools = append(tools, tool)
			return nil
		}
		if kind != "function" && kind != "custom" {
			return fmt.Errorf("namespace 仅支持 namespace/function/custom 子工具")
		}
		name := jsonutil.StringAt(tool, "name")
		flat, err := bind(parent, name)
		if err != nil {
			return err
		}
		if members[flat] != nil {
			return fmt.Errorf("namespace 子工具重复")
		}
		members[flat] = parent
		if len(parent.path)+2+len(name) <= aliasMax {
			room -= 2 * len(parent.path)
			if room < 0 {
				return fmt.Errorf("namespace 工具别名展开超过上限")
			}
			for _, alias := range []string{parent.path + "__" + name, parent.alias + "::" + name} {
				if previous, exists := aliases[alias]; exists && previous != flat {
					ambiguous[alias] = true
				}
				aliases[alias] = flat
			}
		}
		copy := copyCustomMap(tool)
		copy["name"] = flat
		tools = append(tools, copy)
		return nil
	}
	for _, raw := range jsonutil.SliceAt(body, "tools") {
		tool, ok := raw.(map[string]any)
		if !ok {
			return nil, nil, nil, fmt.Errorf("工具定义必须为对象")
		}
		if err := collect(tool, nil); err != nil {
			return nil, nil, nil, err
		}
	}
	resolve := func(namespace, name string) (string, error) {
		if namespace != "" {
			if groups[namespace] == nil && groups[strings.ReplaceAll(namespace, "::", "__")] != nil {
				namespace = strings.ReplaceAll(namespace, "::", "__")
			}
			if strings.TrimSpace(namespace) == "" {
				return "", fmt.Errorf("namespace 工具必须指定名称")
			}
			g := groups[namespace]
			if g == nil {
				g = &toolGroup{path: namespace}
			}
			return bind(g, name)
		}
		if used[name] {
			return name, nil
		}
		if ambiguous[name] {
			return "", fmt.Errorf("namespace 工具引用存在歧义")
		}
		if flat := aliases[name]; flat != "" {
			return flat, nil
		}
		return name, nil
	}

	if _, ok := body["tools"]; ok {
		out["tools"] = tools
	}
	if history, ok := body["input"].([]any); ok {
		var cloned []any
		for i, raw := range history {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			kind := jsonutil.StringAt(item, "type")
			if kind == "function_call" || kind == "custom_tool_call" {
				flat, err := resolve(jsonutil.StringAt(item, "namespace"), jsonutil.StringAt(item, "name"))
				if err != nil {
					return nil, nil, nil, err
				}
				if flat == jsonutil.StringAt(item, "name") && jsonutil.StringAt(item, "namespace") == "" {
					continue
				}
				copy := copyCustomMap(item)
				if cloned == nil {
					cloned = append([]any(nil), history...)
				}
				copy["name"] = flat
				delete(copy, "namespace")
				cloned[i] = copy
			}
		}
		if cloned != nil {
			out["input"] = cloned
		}
	}
	if choice, ok := body["tool_choice"].(map[string]any); ok {
		if jsonutil.StringAt(choice, "type") == "namespace" {
			namespace := jsonutil.StringAt(choice, "name")
			if groups[namespace] == nil {
				namespace = strings.ReplaceAll(namespace, "::", "__")
			}
			if groups[namespace] == nil {
				return nil, nil, nil, fmt.Errorf("tool_choice 指向未声明的 namespace")
			}
			selected := []any{}
			for _, raw := range tools {
				tool, _ := raw.(map[string]any)
				for g := members[jsonutil.StringAt(tool, "name")]; g != nil; g = g.parent {
					if g.path == namespace {
						selected = append(selected, raw)
						break
					}
				}
			}
			out["tools"], out["tool_choice"] = selected, "auto"
		} else {
			name := jsonutil.FirstString(jsonutil.StringAt(choice, "name"), jsonutil.StringAt(choice, "function", "name"))
			namespace := jsonutil.StringAt(choice, "namespace")
			flat, err := resolve(namespace, name)
			if err != nil {
				return nil, nil, nil, err
			}
			if namespace != "" && members[flat] == nil {
				return nil, nil, nil, fmt.Errorf("tool_choice 指向未声明的 namespace 工具")
			}
			_, nested := choice["function"].(map[string]any)
			if flat != name || namespace != "" || nested {
				copy := copyCustomMap(choice)
				copy["name"] = flat
				delete(copy, "function")
				delete(copy, "namespace")
				out["tool_choice"] = copy
			}
		}
	}

	forced := jsonutil.StringAt(out, "tool_choice", "name")
	for g := members[forced]; g != nil; g = g.parent {
		g.reference = forced
	}
	for _, raw := range jsonutil.SliceAt(out, "tools") {
		tool, _ := raw.(map[string]any)
		flat := jsonutil.StringAt(tool, "name")
		g := members[flat]
		if g == nil {
			continue
		}
		var b strings.Builder
		original := mapping[flat]
		description := jsonutil.StringAt(tool, "description")
		b.Grow(len(g.label) + len(original.Name) + len(description) + min(len(g.guidance), 80) + 24)
		b.WriteString("Tool identity: ")
		b.WriteString(g.label)
		b.WriteByte('.')
		b.WriteString(original.Name)
		b.WriteString(".\n")
		originalGuidance := g.describe(&b, flat)
		room -= b.Len() - len(original.Name) - originalGuidance
		if room < 0 {
			return nil, nil, nil, fmt.Errorf("namespace 工具说明展开超过上限")
		}
		b.WriteString(description)
		tool["description"] = strings.TrimSpace(b.String())
	}
	prepared, custom, err := PrepareCustomTools(out)
	return prepared, custom, mapping, err
}
