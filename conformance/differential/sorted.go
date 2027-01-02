package differential

import (
	"encoding/json"
	"slices"
	"strings"
)

// sorted puts the maps of a stored value in order: the metadata of a task, and the result of
// a worker with all that is in it. The Go server writes them in an order that changes from
// one write to the next. No answer shows that order: there the names are sorted, and have
// to be. Everything else in a stored value keeps its order.
func sorted(value string) string {
	members := split(value, '{')
	if members == nil {
		return value
	}
	for i, member := range members {
		if name, own, _ := strings.Cut(member, ":"); name == `"metadata"` || name == `"result"` {
			members[i] = name + ":" + sortedDeep(own)
		}
	}
	return "{" + strings.Join(members, ",") + "}"
}

func sortedDeep(value string) string {
	if items := split(value, '['); items != nil {
		for i := range items {
			items[i] = sortedDeep(items[i])
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	members := split(value, '{')
	if members == nil {
		return value
	}
	for i, member := range members {
		name, own := cutMember(member)
		members[i] = name + ":" + sortedDeep(own)
	}
	slices.Sort(members)
	return "{" + strings.Join(members, ",") + "}"
}

// cutMember takes "name":value apart. A name can have a colon in it.
func cutMember(member string) (name, value string) {
	decoder := json.NewDecoder(strings.NewReader(member))
	if _, err := decoder.Token(); err != nil {
		return member, "" // split has read it before, so it is a name
	}
	end := int(decoder.InputOffset())
	return member[:end], member[min(end+1, len(member)):]
}

// split takes a compact JSON object or array apart into its members, each of them as it is
// written. It returns nil for anything else: that is compared as it is.
func split(text string, open json.Delim) []string {
	decoder := json.NewDecoder(strings.NewReader(text))
	if first, err := decoder.Token(); err != nil || first != open {
		return nil
	}
	members := []string{}
	for start := 1; decoder.More(); start = int(decoder.InputOffset()) + 1 {
		if open == '{' {
			if _, err := decoder.Token(); err != nil {
				return nil
			}
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil
		}
		members = append(members, text[start:decoder.InputOffset()])
	}
	if _, err := decoder.Token(); err != nil || int(decoder.InputOffset()) != len(text) {
		return nil
	}
	return members
}
