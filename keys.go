// Copyright (c) 2026 Visvasity LLC

package kvgobs

// Key layout (SPEC §4). All records live under the Store's single keyspace, in
// five type-namespaced classes. "/" is the fixed structural path separator
// between segments and never appears inside <tid> (§9.2) or an <enc> value
// (§9.1). "+" (0x2B) marks the boundary after each variable component and before
// the trailing object key; it sorts below every base64 alphabet symbol and never
// occurs inside an <enc> value, so component boundaries are unambiguous and
// prefix ordering holds (SPEC §4 note 1, §9.3).
const (
	classPrimary  = "/o/"    // <ks>/o/<tid>/<key>              -> T
	classGlobal   = "/x/"    // <ks>/x/<tid>/<field>/<enc>+<key> -> <key>
	classScoped   = "/s/"    // <ks>/s/<tid>/<name>/<sv>+<ov>+<key> -> <key>
	classManifest = "/m/"    // <ks>/m/<tid>/<key>              -> []string
	classMeta     = "/meta/" // <ks>/meta/<tid>                 -> IndexDescriptor

	sep = "+" // boundary before the object key (and between scoped components)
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

// globalIndexKey is the storage key of one global-index entry: within type
// <tid>, field <field>, the order-preserving encoding <enc> of the field value,
// then the object key (SPEC §4).
func (s *Store) globalIndexKey(tid, field, enc, key string) string {
	return s.keyspace + classGlobal + tid + "/" + field + "/" + enc + sep + key
}

// globalFieldPrefix is the prefix covering every entry of one global index
// (type <tid>, field <field>), the base of an ordered scan (SPEC §7.5).
func (s *Store) globalFieldPrefix(tid, field string) string {
	return s.keyspace + classGlobal + tid + "/" + field + "/"
}

// scopedIndexKey is the storage key of one scoped-index entry: within type
// <tid> and index <name> ("scope~order"), the encoded scope value <encSV>, the
// encoded order value <encOV>, then the object key (SPEC §4).
func (s *Store) scopedIndexKey(tid, name, encSV, encOV, key string) string {
	return s.keyspace + classScoped + tid + "/" + name + "/" + encSV + sep + encOV + sep + key
}

// scopedScopePrefix is the prefix covering every entry of one scope value within
// a scoped index — the sub-range a scoped scan is confined to, so it never reads
// another scope's entries (SPEC §7.6). The trailing sep closes the scope
// component so a scope value can never be the prefix of a longer one.
func (s *Store) scopedScopePrefix(tid, name, encSV string) string {
	return s.keyspace + classScoped + tid + "/" + name + "/" + encSV + sep
}

// manifestKey is the storage key of the manifest for object <key> of type
// <tid>: the list of index keys that object currently occupies (SPEC §4, §7.2).
func (s *Store) manifestKey(tid, key string) string {
	return s.keyspace + classManifest + tid + "/" + key
}

// metaKey is the storage key of the persisted IndexDescriptor for type <tid>
// (SPEC §4, §7.7).
func (s *Store) metaKey(tid string) string {
	return s.keyspace + classMeta + tid
}
