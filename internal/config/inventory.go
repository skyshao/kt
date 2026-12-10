// Package config loads Ansible-compatible inventory, layered group_vars/all/*.yml
// configurations, and validates schema constraints.
package config

import (
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Host represents a resolved target host from inventory/hosts.yml.
type Host struct {
	Name   string
	Addr   string
	User   string
	Port   int
	Arch   string
	Groups []string
	Vars   map[string]any
}

// Inventory stores parsed hosts and group memberships in deterministic order.
type Inventory struct {
	Hosts      []Host
	hostIndex  map[string]int
	groupHosts map[string][]string
}

// LoadInventory parses an Ansible YAML inventory file.
func LoadInventory(invPath string) (*Inventory, error) {
	data, err := os.ReadFile(invPath)
	if err != nil {
		return nil, fmt.Errorf("read inventory %s: %w", invPath, err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parse inventory %s: %w", invPath, err)
	}

	inv := &Inventory{
		hostIndex:  make(map[string]int),
		groupHosts: make(map[string][]string),
	}

	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		for _, pair := range mappingPairs(root.Content[0]) {
			inv.walkGroupNode(pair.key, pair.val, nil, nil)
		}
	}
	return inv, nil
}

type nodePair struct {
	key string
	val *yaml.Node
}

func mappingPairs(n *yaml.Node) []nodePair {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	out := make([]nodePair, 0, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		out = append(out, nodePair{key: n.Content[i].Value, val: n.Content[i+1]})
	}
	return out
}

func (inv *Inventory) walkGroupNode(groupName string, grpNode *yaml.Node, ancestors []string, inheritedVars map[string]any) {
	mergedVars := copyMap(inheritedVars)
	var hostsNode, childrenNode *yaml.Node

	for _, pair := range mappingPairs(grpNode) {
		switch pair.key {
		case "vars":
			var v map[string]any
			if err := pair.val.Decode(&v); err == nil {
				for k, val := range v {
					mergedVars[k] = val
				}
			}
		case "hosts":
			hostsNode = pair.val
		case "children":
			childrenNode = pair.val
		}
	}

	chain := append(append([]string{}, ancestors...), groupName)

	for _, hPair := range mappingPairs(hostsNode) {
		hv := copyMap(mergedVars)
		var rawHV map[string]any
		if hPair.val != nil && hPair.val.Kind == yaml.MappingNode {
			if err := hPair.val.Decode(&rawHV); err == nil {
				for k, val := range rawHV {
					hv[k] = val
				}
			}
		}
		inv.upsertHost(hPair.key, chain, hv)
	}

	for _, cPair := range mappingPairs(childrenNode) {
		inv.walkGroupNode(cPair.key, cPair.val, chain, mergedVars)
	}
}

func (inv *Inventory) upsertHost(name string, groupChain []string, vars map[string]any) {
	idx, exists := inv.hostIndex[name]
	if !exists {
		idx = len(inv.Hosts)
		inv.hostIndex[name] = idx
		inv.Hosts = append(inv.Hosts, Host{
			Name: name,
			Vars: make(map[string]any),
		})
	}
	h := &inv.Hosts[idx]
	for k, v := range vars {
		h.Vars[k] = v
	}

	for _, g := range groupChain {
		if !containsStr(h.Groups, g) {
			h.Groups = append(h.Groups, g)
		}
		if !containsStr(inv.groupHosts[g], name) {
			inv.groupHosts[g] = append(inv.groupHosts[g], name)
		}
	}
	if !containsStr(h.Groups, "all") {
		h.Groups = append(h.Groups, "all")
	}
	if !containsStr(inv.groupHosts["all"], name) {
		inv.groupHosts["all"] = append(inv.groupHosts["all"], name)
	}

	h.Addr = cleanVarStr(h.Vars["ansible_host"])
	if h.Addr == "" {
		h.Addr = h.Name
	}
	h.User = cleanVarStr(h.Vars["ansible_user"])
	h.Arch = cleanVarStr(h.Vars["node_arch"])
	h.Port = parseIntDefault(h.Vars["ansible_port"], 0)
}

// MatchHosts resolves Ansible-style host patterns (union ,/:, intersection :&, exclusion :!, globs *).
func (inv *Inventory) MatchHosts(pattern string) ([]Host, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == "all" {
		out := make([]Host, len(inv.Hosts))
		copy(out, inv.Hosts)
		return out, nil
	}

	terms := splitPatternTerms(pattern)
	selected := make(map[string]bool)

	for i, rawTerm := range terms {
		if rawTerm == "" {
			continue
		}
		op := byte('+') // union
		atom := rawTerm
		if rawTerm[0] == '!' || rawTerm[0] == '&' {
			op = rawTerm[0]
			atom = rawTerm[1:]
		}
		if i == 0 && (op == '!' || op == '&') {
			// Implicit "all" before leading ! or &
			for _, h := range inv.Hosts {
				selected[h.Name] = true
			}
		}

		matched := inv.matchAtom(atom)
		switch op {
		case '+':
			for name := range matched {
				selected[name] = true
			}
		case '&':
			for name := range selected {
				if !matched[name] {
					delete(selected, name)
				}
			}
		case '!':
			for name := range matched {
				delete(selected, name)
			}
		}
	}

	var out []Host
	for _, h := range inv.Hosts {
		if selected[h.Name] {
			out = append(out, h)
		}
	}
	return out, nil
}

// GroupHosts returns the hostnames belonging to groupName in deterministic order.
func (inv *Inventory) GroupHosts(groupName string) []string {
	members := inv.groupHosts[groupName]
	out := make([]string, len(members))
	copy(out, members)
	return out
}

// LookupHost finds a host by exact name.
func (inv *Inventory) LookupHost(name string) (Host, bool) {
	idx, ok := inv.hostIndex[name]
	if !ok {
		return Host{}, false
	}
	return inv.Hosts[idx], true
}

func (inv *Inventory) matchAtom(atom string) map[string]bool {
	res := make(map[string]bool)
	if atom == "" {
		return res
	}
	if atom == "all" || atom == "*" {
		for _, h := range inv.Hosts {
			res[h.Name] = true
		}
		return res
	}
	if members, ok := inv.groupHosts[atom]; ok {
		for _, m := range members {
			res[m] = true
		}
		return res
	}
	if _, ok := inv.hostIndex[atom]; ok {
		res[atom] = true
		return res
	}
	if strings.ContainsAny(atom, "*?[") {
		for gName, members := range inv.groupHosts {
			if ok, _ := path.Match(atom, gName); ok {
				for _, m := range members {
					res[m] = true
				}
			}
		}
		for _, h := range inv.Hosts {
			if ok, _ := path.Match(atom, h.Name); ok {
				res[h.Name] = true
			}
		}
	}
	return res
}

func splitPatternTerms(pattern string) []string {
	var terms []string
	var cur strings.Builder
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		if ch == ',' || ch == ':' {
			if cur.Len() > 0 {
				terms = append(terms, strings.TrimSpace(cur.String()))
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		terms = append(terms, strings.TrimSpace(cur.String()))
	}
	return terms
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cleanVarStr(v any) string {
	if v == nil {
		return ""
	}
	s := strings.TrimSpace(fmt.Sprintf("%v", v))
	if strings.Contains(s, "{{") && strings.Contains(s, "}}") {
		return ""
	}
	return s
}

func parseIntDefault(v any, def int) int {
	if v == nil {
		return def
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case string:
		if p, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return p
		}
	}
	return def
}

func containsStr(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}
