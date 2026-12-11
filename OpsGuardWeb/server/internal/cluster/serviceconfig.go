// 服务配置快照里的 monitoring 块。
//
// swarm spec 不承载监控：monitoring 只存在于管理端的配置快照和 Worker 的持久化
// 存储里。Worker 从线上 spec 反解出的配置因此以 `monitoring: {}` 结尾——收编，
// 以及以这份反解为预填的编辑保存，若拿它整份覆盖快照，快照里的监控块就被抹掉
// 了。下发侧同理：未提及 monitoring 的配置不改动 Worker 上已注册的监控，快照若
// 在此时把监控块丢掉，两边就对不上了（下次 service_get → service_update 会把
// 监控回滚）。
package cluster

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

// AdoptServiceConfig 收编：把 Worker 反解出的线上配置写回服务配置快照，
// monitoring 块沿用原快照（见文件头）。返回收编前快照的更新时间（零值 = 此前
// 无快照）。
func (s *Service) AdoptServiceConfig(clusterName, service, liveConfig string) (time.Time, error) {
	prev, merged, err := s.preservingMonitoring(clusterName, service, liveConfig)
	if err != nil {
		return time.Time{}, err
	}
	if err := s.store.PutServiceConfig(clusterName, service, merged); err != nil {
		return time.Time{}, err
	}
	return prev, nil
}

// SaveServiceConfigPreservingMonitoring 保存（覆盖）服务配置快照；incoming 没提
// monitoring 时沿用原快照的 monitoring 块，其余与 SaveServiceConfig 相同。
func (s *Service) SaveServiceConfigPreservingMonitoring(clusterName, service, incoming string) error {
	_, merged, err := s.preservingMonitoring(clusterName, service, incoming)
	if err != nil {
		return err
	}
	return s.store.PutServiceConfig(clusterName, service, merged)
}

// preservingMonitoring 读出原快照并把 incoming 与之并好：返回原快照的更新时间
// 与应落盘的配置体。没有原快照时 incoming 原样落盘。
func (s *Service) preservingMonitoring(clusterName, service, incoming string) (time.Time, string, error) {
	sc, err := s.store.GetServiceConfig(clusterName, service)
	if err != nil || sc == nil {
		return time.Time{}, incoming, err
	}
	return sc.UpdatedAt, PreserveMonitoring(incoming, sc.Config), nil
}

// PreserveMonitoring incoming 没提 monitoring 而 stored 提了时，把 stored 的
// monitoring 块并回 incoming；其余情况 incoming 原样返回。
func PreserveMonitoring(incoming, stored string) string {
	storedKey, storedBlock := configMonitoring(stored)
	if !monitoringMentioned(storedBlock) {
		return incoming
	}
	if _, cur := configMonitoring(incoming); monitoringMentioned(cur) {
		return incoming // incoming 自己带了监控块：以它为准
	}
	merged, err := WithMonitoringBlock(incoming, storedKey, storedBlock)
	if err != nil {
		return incoming // 并不进去就别动它：配置体的其余部分不能因为监控块丢失
	}
	return merged
}

// ConfigMentionsMonitoring 报告配置文本是否带了「说了什么」的 monitoring 块
// （口径见 monitoringMentioned）：有检查项，或显式写了 enabled 键。
func ConfigMentionsMonitoring(config string) bool {
	_, block := configMonitoring(config)
	return monitoringMentioned(block)
}

// WithMonitoringBlock 把 config 根上的 monitoring 块换成 block（原配置没有该块
// 时追加到末尾）。key 是块对应的键节点，可 nil：给了就把键上的注释一并带过去
// （如「监控配置已从告警规则恢复」这类写在 monitoring: 上方的说明）。已是同样的
// 块时原样返回，不重排配置文本。
func WithMonitoringBlock(config string, key, block *yaml.Node) (string, error) {
	if block == nil {
		return config, nil
	}
	// JSON 配置体在 JSON 对象层面合并：往流式文档里插一个块级 YAML 块，出来的是
	// 两不像，不再是合法 JSON。
	if json.Valid([]byte(config)) {
		return withMonitoringBlockJSON(config, block)
	}
	doc, root, err := parseConfigText(config)
	if err != nil {
		return "", err
	}
	newKey := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "monitoring"}
	if key != nil {
		newKey.HeadComment, newKey.LineComment, newKey.FootComment = key.HeadComment, key.LineComment, key.FootComment
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "monitoring" {
			continue
		}
		if sameNode(root.Content[i+1], block) {
			return config, nil
		}
		root.Content[i+1] = block // 原位替换：保留键的位置
		if key != nil {
			root.Content[i] = newKey
		}
		return marshalDoc(doc)
	}
	root.Content = append(root.Content, newKey, block)
	return marshalDoc(doc)
}

// withMonitoringBlockJSON 是 WithMonitoringBlock 的 JSON 路径：根对象换成
// map[string]json.RawMessage 后替换 monitoring 键再编码（键按字典序，无注释）。
func withMonitoringBlockJSON(config string, block *yaml.Node) (string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(config), &obj); err != nil {
		return "", fmt.Errorf("parse config: %w", err)
	}
	if obj == nil {
		return "", fmt.Errorf("config root is not an object")
	}
	var v any
	if err := block.Decode(&v); err != nil {
		return "", fmt.Errorf("decode monitoring block: %w", err)
	}
	mon, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("marshal monitoring: %w", err)
	}
	if cur, ok := obj["monitoring"]; ok && jsonEqual(cur, mon) {
		return config, nil
	}
	obj["monitoring"] = mon
	out, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("marshal config: %w", err)
	}
	return string(out), nil
}

// jsonEqual 比较两段 JSON 是否等价（忽略空白）。
func jsonEqual(a, b []byte) bool {
	var ac, bc bytes.Buffer
	if json.Compact(&ac, a) != nil || json.Compact(&bc, b) != nil {
		return false
	}
	return bytes.Equal(ac.Bytes(), bc.Bytes())
}

func marshalDoc(doc *yaml.Node) (string, error) {
	out, err := yaml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("marshal config: %w", err)
	}
	return string(out), nil
}

// configMonitoring 返回配置文本根上 monitoring 条目的键节点与块节点；文本解析
// 不了或没有该块时返回 nil。
func configMonitoring(config string) (*yaml.Node, *yaml.Node) {
	_, root, err := parseConfigText(config)
	if err != nil {
		return nil, nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "monitoring" {
			return root.Content[i], root.Content[i+1]
		}
	}
	return nil, nil
}

// monitoringMentioned 判断 monitoring 块是否「说了什么」：带检查项，或显式写了
// enabled 键——enabled: false 也是明确表态。缺块、null、空映射、空列表都算没提。
// 与 Worker 侧 config.MonitoringMentioned 同一口径。
func monitoringMentioned(block *yaml.Node) bool {
	if block == nil || block.Tag == "!!null" {
		return false
	}
	if block.Kind != yaml.MappingNode {
		return true // 不是映射（别名、标量）：内容未知，按提及处理
	}
	for i := 0; i+1 < len(block.Content); i += 2 {
		key, val := block.Content[i], block.Content[i+1]
		if key.Value == "enabled" {
			if val.Tag != "!!null" {
				return true
			}
			continue
		}
		switch val.Kind {
		case yaml.SequenceNode, yaml.MappingNode:
			if len(val.Content) > 0 {
				return true
			}
		case yaml.ScalarNode:
			if val.Tag != "!!null" && val.Value != "" {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// parseConfigText 把配置体（YAML；JSON 是其子集）解析成文档，返回文档与根映射。
func parseConfigText(text string) (*yaml.Node, *yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, nil, fmt.Errorf("parse config: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("config root is not a mapping")
	}
	return &doc, doc.Content[0], nil
}

// sameNode 按序列化结果比较两个节点是否相同（忽略行号列号）。
func sameNode(a, b *yaml.Node) bool {
	ab, aerr := yaml.Marshal(a)
	bb, berr := yaml.Marshal(b)
	return aerr == nil && berr == nil && string(ab) == string(bb)
}
