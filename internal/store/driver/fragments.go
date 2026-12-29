package driver

import (
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs/internal/store"
	"github.com/brambrist/ucs/source"
)

const maxBSONDocument = 16 << 20

// errScopeInconsistent reports a scope whose stored type, name or parent
// differs from the source that declares it.
var errScopeInconsistent = errors.New("configuration scope is inconsistent with the source")

// storedRevision is the on-disk shape of a revision. Source holds the native
// document of a live revision. YAML holds the source only while a revision is
// still in the legacy format, before MigrateLegacyReport converts it.
type storedRevision struct {
	Application  string         `bson:"application"`
	Number       int64          `bson:"number"`
	Deleted      bool           `bson:"deleted"`
	YAML         []byte         `bson:"yaml,omitempty"`
	Actor        string         `bson:"actor"`
	Operation    string         `bson:"operation"`
	CreatedAt    time.Time      `bson:"createdat"`
	RollbackFrom int64          `bson:"rollbackfrom"`
	Source       map[string]any `bson:"source,omitempty"`
}

// encodeRevision converts a revision into its stored shape: the source becomes
// the native document that the fragments and the current values derive from.
// A tombstone stores no source.
func encodeRevision(v store.Revision) (storedRevision, error) {
	record := storedRevision{
		Application: v.Application, Number: v.Number, Deleted: v.Deleted, Actor: v.Actor,
		Operation: v.Operation, CreatedAt: v.CreatedAt, RollbackFrom: v.RollbackFrom,
	}
	if v.Deleted {
		return record, nil
	}

	document, err := source.DecodeDocument(v.YAML)
	if err != nil {
		return record, fmt.Errorf("revision %s/%d: %w", v.Application, v.Number, err)
	}

	rendered, err := source.EncodeDocument(document)
	if err != nil {
		return record, fmt.Errorf("revision %s/%d: %w", v.Application, v.Number, err)
	}

	if len(rendered) > source.MaxSourceBytes {
		return record, fmt.Errorf("revision %s/%d: %w: rendered source exceeds 16 MiB", v.Application, v.Number, store.ErrInvalidStorage)
	}

	record.Source = document

	return record, nil
}

// revision returns the revision in the form the store publishes it, with the
// source it is stored with.
func (r storedRevision) revision() store.Revision {
	return store.Revision{
		Application: r.Application, Number: r.Number, Deleted: r.Deleted, YAML: r.YAML, Actor: r.Actor,
		Operation: r.Operation, CreatedAt: r.CreatedAt, RollbackFrom: r.RollbackFrom,
	}
}

// render returns the revision with its YAML rendered from the native source.
// A revision without a source, a tombstone or a legacy one, is returned as it
// is stored.
func (r storedRevision) render() (store.Revision, error) {
	if r.Source != nil {
		var err error
		if r.YAML, err = source.EncodeDocument(nativeDocument(r.Source)); err != nil {
			return store.Revision{}, fmt.Errorf("revision %s/%d: %w", r.Application, r.Number, err)
		}
	}

	return r.revision(), nil
}

func (r storedRevision) metadata() store.RevisionMetadata {
	return store.RevisionMetadata{Number: r.Number, Deleted: r.Deleted, Actor: r.Actor, Operation: r.Operation, CreatedAt: r.CreatedAt}
}

// marshalRevision encodes a revision for storage and enforces the BSON
// document limit before the server does. The encoded bytes are inserted as
// they are, so the document is marshaled once.
func marshalRevision(record storedRevision) (bson.Raw, error) {
	raw, err := bson.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("revision %s/%d: %w: %w", record.Application, record.Number, store.ErrInvalidStorage, err)
	}

	if len(raw) > maxBSONDocument {
		return nil, fmt.Errorf("revision %s/%d: %w: configuration document exceeds 16 MiB BSON limit", record.Application, record.Number, store.ErrInvalidStorage)
	}

	return bson.Raw(raw), nil
}

type configScope struct {
	ID       string `bson:"_id"`
	Type     string `bson:"type"`
	Name     string `bson:"name"`
	ParentID string `bson:"parent_id,omitempty"`
	Deleted  bool   `bson:"is_deleted"`
}

type configFragment struct {
	Application string `bson:"application_id"`
	Scope       string `bson:"scope_id"`
	Name        string `bson:"fragment"`
	Revision    int64  `bson:"revision"`
	Data        any    `bson:"data"`
	Global      any    `bson:"global"`
	HasGlobal   bool   `bson:"has_global,omitempty"`
	Deleted     bool   `bson:"is_deleted"`
}

type fragmentKey struct{ scope, name string }

func (f configFragment) key() fragmentKey {
	return fragmentKey{f.Scope, f.Name}
}

func (f configFragment) filter() bson.M {
	return bson.M{"application_id": f.Application, "scope_id": f.Scope, "fragment": f.Name}
}

type sourceScope struct {
	configScope
	values map[string]any
}

func sourceScopes(document map[string]any) []sourceScope {
	result := []sourceScope{{configScope: configScope{ID: "default", Type: "default", Name: "default"}}}
	add := func(id, kind, name, parent string, values map[string]any) {
		result = append(result, sourceScope{configScope{id, kind, name, parent, false}, values})
	}
	addZones := func(parent string, local map[string]any) {
		zones, hosts := asMap(local["zones"]), asMap(local["hosts"])
		for zone, values := range zones {
			id := parent + "/zone/" + url.PathEscape(zone)
			add(id, "zone", zone, parent, asMap(values))
		}

		for zone, servers := range hosts {
			id := parent + "/zone/" + url.PathEscape(zone)
			if _, ok := zones[zone]; !ok {
				add(id, "zone", zone, parent, nil)
			}

			for host, values := range asMap(servers) {
				add(id+"/server/"+url.PathEscape(host), "server", host, id, asMap(values))
			}
		}
	}

	overrides := asMap(document["overrides"])
	if len(asMap(overrides["zones"])) != 0 || len(asMap(overrides["hosts"])) != 0 {
		add("legacy", "dc", "legacy", "default", nil)
		addZones("legacy", overrides)
	}

	for name, value := range asMap(overrides["dcs"]) {
		id := "dc/" + url.PathEscape(name)
		dc := asMap(value)
		add(id, "dc", name, "default", asMap(dc["values"]))
		addZones(id, dc)
	}

	return result
}

func desiredFragments(v store.Revision, document map[string]any, scopes []sourceScope) []configFragment {
	var result []configFragment
	if v.Deleted {
		return result
	}

	global := asMap(asMap(document["overrides"])["global"])
	for name, field := range asMap(document["schema"]) {
		value, hasGlobal := global[name]
		result = append(result, configFragment{
			Application: v.Application, Scope: "default",
			Name: name, Revision: v.Number, Data: asMap(field)["default"], Global: value, HasGlobal: hasGlobal,
		})
	}

	for _, scope := range scopes {
		for name, value := range scope.values {
			result = append(result, configFragment{
				Application: v.Application, Scope: scope.ID,
				Name: name, Revision: v.Number, Data: value,
			})
		}
	}

	return result
}

// replaceFragments materializes the current values of a live revision and
// retires the fragments of the revision it replaces. The caller holds the
// namespace lock, which serializes these writes with scope deletions and
// restores.
func (t *transaction) replaceFragments(record storedRevision) error {
	scopes := sourceScopes(record.Source)
	if !record.Deleted {
		if err := t.ensureScopes(scopes); err != nil {
			return fmt.Errorf("revision %s/%d: %w", record.Application, record.Number, err)
		}
	}

	current, err := t.activeFragments(record.Application)
	if err != nil {
		return err
	}

	var writes []mongo.WriteModel

	for _, fragment := range desiredFragments(record.revision(), record.Source, scopes) {
		old, exists := current[fragment.key()]
		delete(current, fragment.key())

		if exists && reflect.DeepEqual(old.Data, fragment.Data) &&
			old.HasGlobal == fragment.HasGlobal && reflect.DeepEqual(old.Global, fragment.Global) {
			continue
		}

		if err := checkBSONSize(fragment); err != nil {
			return fmt.Errorf("revision %s/%d: %w", record.Application, record.Number, err)
		}

		writes = append(writes, mongo.NewReplaceOneModel().SetFilter(fragment.filter()).
			SetReplacement(fragment).SetUpsert(true))
	}

	for _, fragment := range current {
		writes = append(writes, mongo.NewUpdateOneModel().SetFilter(fragment.filter()).
			SetUpdate(bson.M{"$set": bson.M{"is_deleted": true, "revision": record.Number}}))
	}

	if len(writes) == 0 {
		return nil
	}

	if _, err := t.fragments.BulkWrite(t.ctx, writes); err != nil {
		return fmt.Errorf("write configuration fragments of revision %s/%d: %w", record.Application, record.Number, err)
	}

	return nil
}

// ensureScopes creates the scopes a revision declares that do not exist yet. A
// scope that exists with other properties than the source declares, or one
// that was deleted, is an error: scope ids are shared by every application,
// so the stored tree is the only authority on them.
func (t *transaction) ensureScopes(scopes []sourceScope) error {
	ids := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		ids = append(ids, scope.ID)
	}

	cursor, err := t.scopes.Find(t.ctx, bson.M{"_id": bson.M{"$in": ids}})
	if err != nil {
		return fmt.Errorf("read configuration scopes: %w", err)
	}

	var existing []configScope
	if err := cursor.All(t.ctx, &existing); err != nil {
		return fmt.Errorf("read configuration scopes: %w", err)
	}

	byID := make(map[string]configScope, len(existing))
	for _, scope := range existing {
		byID[scope.ID] = scope
	}

	var writes []mongo.WriteModel

	for _, scope := range scopes {
		old, ok := byID[scope.ID]
		if !ok {
			writes = append(writes, mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": scope.ID}).
				SetUpdate(bson.M{"$setOnInsert": scope.configScope}).SetUpsert(true))

			continue
		}

		if old.Deleted {
			return fmt.Errorf("configuration scope %q: %w", scope.ID, store.ErrScopeDeleted)
		}

		if old != scope.configScope {
			return fmt.Errorf("configuration scope %q: %w: stored as %s %q under %q, declared as %s %q under %q",
				scope.ID, errScopeInconsistent, old.Type, old.Name, old.ParentID, scope.Type, scope.Name, scope.ParentID)
		}
	}

	if len(writes) == 0 {
		return nil
	}

	if _, err := t.scopes.BulkWrite(t.ctx, writes); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return errNamespaceRace
		}

		return fmt.Errorf("write configuration scopes: %w", err)
	}

	return nil
}

func (t *transaction) activeFragments(app string) (map[fragmentKey]configFragment, error) {
	cursor, err := t.fragments.Find(t.ctx, bson.M{"application_id": app, "is_deleted": false})
	if err != nil {
		return nil, fmt.Errorf("read configuration fragments of application %q: %w", app, err)
	}

	var fragments []configFragment
	if err := cursor.All(t.ctx, &fragments); err != nil {
		return nil, fmt.Errorf("read configuration fragments of application %q: %w", app, err)
	}

	result := make(map[fragmentKey]configFragment, len(fragments))
	for _, fragment := range fragments {
		result[fragment.key()] = fragment.native()
	}

	return result, nil
}

// native returns the fragment with its values converted to the types that a
// parsed source carries, so that a stored value compares equal to the value it
// was written from.
func (f configFragment) native() configFragment {
	f.Data, f.Global = nativeValue(f.Data), nativeValue(f.Global)
	return f
}

// CurrentRevision reconstructs current values from the materialized fragments
// and uses the revision's native schema and scope declarations as its template.
func (t *transaction) CurrentRevision(app string, number int64) (store.Revision, error) {
	var record storedRevision

	err := t.revisions.FindOne(t.ctx, bson.M{
		"application": app, "number": number,
		"is_deleted": bson.M{"$ne": true},
	}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return store.Revision{}, fmt.Errorf("revision %s/%d: %w", app, number, store.ErrMissing)
	}

	if err != nil {
		return store.Revision{}, fmt.Errorf("read revision %s/%d: %w", app, number, err)
	}

	if record.Source == nil {
		return record.render()
	}

	fragments, err := t.activeFragments(app)
	if err != nil {
		return store.Revision{}, err
	}

	return reconstruct(record, fragments)
}

// reconstruct renders a revision from its fragments: the default of every
// schema field, the global overrides and the overrides of each declared scope
// take the values the fragments hold. A revision without a source is returned
// as stored.
func reconstruct(record storedRevision, fragments map[fragmentKey]configFragment) (store.Revision, error) {
	if record.Source == nil {
		return record.render()
	}

	document := nativeDocument(record.Source)

	global := asMap(asMap(document["overrides"])["global"])
	for name, field := range asMap(document["schema"]) {
		fragment, ok := fragments[fragmentKey{"default", name}]
		if !ok {
			return store.Revision{}, fmt.Errorf("revision %s/%d: missing default configuration fragment %q", record.Application, record.Number, name)
		}

		asMap(field)["default"] = fragment.Data

		delete(global, name)

		if fragment.HasGlobal {
			if global == nil {
				return store.Revision{}, fmt.Errorf("revision %s/%d: missing global override declaration for fragment %q", record.Application, record.Number, name)
			}

			global[name] = fragment.Global
		}
	}

	for _, scope := range sourceScopes(document) {
		for name := range scope.values {
			fragment, ok := fragments[fragmentKey{scope.ID, name}]
			if !ok {
				delete(scope.values, name)
				continue
			}

			scope.values[name] = fragment.Data
		}
	}

	record.Source = document

	return record.render()
}

func checkBSONSize(value any) error {
	raw, err := bson.Marshal(value)
	if err != nil {
		return fmt.Errorf("%w: %w", store.ErrInvalidStorage, err)
	}

	if len(raw) > maxBSONDocument {
		return fmt.Errorf("%w: configuration document exceeds 16 MiB BSON limit", store.ErrInvalidStorage)
	}

	return nil
}

func asMap(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

func nativeDocument(document map[string]any) map[string]any {
	for key, value := range document {
		document[key] = nativeValue(value)
	}

	return document
}

// nativeValue converts a value as BSON decodes it into the type a parsed YAML
// source carries: int for every integer that fits, map and slice for embedded
// documents and arrays.
func nativeValue(value any) any {
	switch v := value.(type) {
	case bson.D:
		result := make(map[string]any, len(v))
		for _, field := range v {
			result[field.Key] = nativeValue(field.Value)
		}

		return result
	case map[string]any:
		return nativeDocument(v)
	case bson.M:
		return nativeDocument(map[string]any(v))
	case bson.A:
		items := make([]any, len(v))
		for i, child := range v {
			items[i] = nativeValue(child)
		}

		return items
	case int32:
		return int(v)
	case int64:
		if int64(int(v)) == v {
			return int(v)
		}
	}

	return value
}
