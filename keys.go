// Copyright (c) 2026 Visvasity LLC

package gobdb

import "strings"

// Key layout (SPEC §4). All records live under the Store's single keyspace, in
// six type-namespaced classes. <tid> is the stable type id and <ix> the stable
// index id (SPEC §9) — both caller-assigned, key-safe (no "/", no "+"), and
// independent of Go identifiers. "/" is the fixed structural path separator
// between segments. "+" (0x2B) marks the boundary after each variable component
// and before the trailing object key; it sorts below every base64 alphabet symbol
// and never occurs inside an <enc> value, so component boundaries are unambiguous
// and prefix ordering holds (SPEC §4 note 1, §9.3).
const (
	classPrimary   = "/o/"    // <ks>/o/<tid>/<key>                    -> T
	classGlobal    = "/x/"    // <ks>/x/<tid>/<ix>/<enc>+<key>         -> <key>
	classScoped    = "/s/"    // <ks>/s/<tid>/<ix>/<sv>+<ov>+<key>     -> <key>
	classComposite = "/i/"    // <ks>/i/<tid>/<name>/<e1>+..+<eN>+<key> -> <key>
	classManifest  = "/m/"    // <ks>/m/<tid>/<key>                    -> []manifestEntry
	classMeta      = "/meta/" // <ks>/meta/<tid>                       -> IndexDescriptor

	sep = "+" // boundary before the object key (and between encoded components)
)

// primaryKey is the storage key of the object <key> of type <tid> (SPEC §4).
func (s *Store) primaryKey(tid, key string) string {
	return s.keyspace + classPrimary + tid + "/" + key
}

// primaryPrefix is the prefix covering every primary of type <tid>, used to
// enumerate all objects of a type (SPEC §7.8).
func (s *Store) primaryPrefix(tid string) string {
	return s.keyspace + classPrimary + tid + "/"
}

// globalIndexKey is the storage key of one global-index entry: within type <tid>,
// index <ix>, the order-preserving encoding <enc> of the field value, then the
// object key (SPEC §4).
func (s *Store) globalIndexKey(tid, ix, enc, key string) string {
	return s.keyspace + classGlobal + tid + "/" + ix + "/" + enc + sep + key
}

// globalIndexPrefix is the prefix covering every entry of one global index
// (type <tid>, index <ix>), the base of an ordered scan (SPEC §7.5).
func (s *Store) globalIndexPrefix(tid, ix string) string {
	return s.keyspace + classGlobal + tid + "/" + ix + "/"
}

// scopedIndexKey is the storage key of one scoped-index entry: within type <tid>
// and index <ix>, the encoded scope value <encSV>, the encoded order value
// <encOV>, then the object key (SPEC §4).
func (s *Store) scopedIndexKey(tid, ix, encSV, encOV, key string) string {
	return s.keyspace + classScoped + tid + "/" + ix + "/" + encSV + sep + encOV + sep + key
}

// scopedScopePrefix is the prefix covering every entry of one scope value within
// a scoped index — the sub-range a scoped scan is confined to, so it never reads
// another scope's entries (SPEC §7.6). The trailing sep closes the scope
// component so a scope value can never be the prefix of a longer one.
func (s *Store) scopedScopePrefix(tid, ix, encSV string) string {
	return s.keyspace + classScoped + tid + "/" + ix + "/" + encSV + sep
}

// compositeIndexPrefix is the prefix covering every entry of one composite index
// (type <tid>, index <name>), the base of a scan (SPEC §7.9).
func (s *Store) compositeIndexPrefix(tid, name string) string {
	return s.keyspace + classComposite + tid + "/" + name + "/"
}

// compositeIndexKey is the storage key of one composite-index entry: within type
// <tid> and index <name>, the order-preserving encodings of the fields in order,
// then the object key (SPEC §7.9). With zero fields it is just the prefix and the
// object key (a membership index, ordered by key).
func (s *Store) compositeIndexKey(tid, name string, encs []string, key string) string {
	var b strings.Builder
	b.WriteString(s.compositeIndexPrefix(tid, name))
	for _, e := range encs {
		b.WriteString(e)
		b.WriteString(sep)
	}
	b.WriteString(key)
	return b.String()
}

// manifestKey is the storage key of the manifest for object <key> of type <tid>:
// the index entries that object currently occupies (SPEC §4, §7.2).
func (s *Store) manifestKey(tid, key string) string {
	return s.keyspace + classManifest + tid + "/" + key
}

// metaKey is the storage key of the persisted IndexDescriptor for type <tid>
// (SPEC §4, §7.7).
func (s *Store) metaKey(tid string) string {
	return s.keyspace + classMeta + tid
}
