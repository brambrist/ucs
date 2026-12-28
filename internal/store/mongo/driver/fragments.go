package driver

import (
	"errors"
	"fmt"
	"net/url"
	"reflect"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	store "github.com/brambrist/ucs/internal/store/mongo"
	"github.com/brambrist/ucs/source"
)

const maxBSONDocument = 16 << 20

type storedRevision struct {
	store.Revision `bson:",inline"`
	Source         map[string]any `bson:"source,omitempty"`
}

func encodeRevision(v store.Revision) (storedRevision, error) {
	record := storedRevision{Revision: v}
	if !v.Deleted {
		document, err := source.DecodeDocument(v.YAML)
		if err != nil {
			return record, err
		}
		rendered, err := source.EncodeDocument(document)
		if err != nil {
			return record, err
		}
		if len(rendered) > source.MaxSourceBytes {
			return record, fmt.Errorf("%w: rendered source exceeds 16 MiB", store.ErrInvalidStorage)
		}
		record.Source = document
	}
	record.YAML = nil
	return record, nil
}

func (r storedRevision) render() (store.Revision, error) {
	if r.Source != nil {
		var err error
		r.YAML, err = source.EncodeDocument(nativeDocument(r.Source))
		return r.Revision, err
	}
	return r.Revision, nil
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

func (t *transaction) replaceFragments(v store.Revision, document map[string]any) error {
	if err := t.LockNamespace(); err != nil {
		return err
	}
	scopes := sourceScopes(document)
	if !v.Deleted {
		if err := t.ensureScopes(scopes); err != nil {
			return err
		}
	}
	current, err := t.activeFragments(v.Application)
	if err != nil {
		return err
	}
	writes := make([]mongo.WriteModel, 0)
	for _, fragment := range desiredFragments(v, document, scopes) {
		old, exists := current[fragment.key()]
		delete(current, fragment.key())
		if exists && reflect.DeepEqual(old.Data, fragment.Data) &&
			old.HasGlobal == fragment.HasGlobal && reflect.DeepEqual(old.Global, fragment.Global) {
			continue
		}
		if err := checkBSONSize(fragment); err != nil {
			return err
		}
		writes = append(writes, mongo.NewReplaceOneModel().SetFilter(fragment.filter()).
			SetReplacement(fragment).SetUpsert(true))
	}
	for _, fragment := range current {
		writes = append(writes, mongo.NewUpdateOneModel().SetFilter(fragment.filter()).
			SetUpdate(bson.M{"$set": bson.M{"is_deleted": true, "revision": v.Number}}))
	}
	if len(writes) == 0 {
		return nil
	}
	_, err = t.fragments.BulkWrite(t.ctx, writes)
	return err
}

func (t *transaction) ensureScopes(scopes []sourceScope) error {
	ids := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		ids = append(ids, scope.ID)
	}
	cursor, err := t.scopes.Find(t.ctx, bson.M{"_id": bson.M{"$in": ids}})
	if err != nil {
		return err
	}
	var existing []configScope
	if err := cursor.All(t.ctx, &existing); err != nil {
		return err
	}
	byID := make(map[string]configScope, len(existing))
	for _, scope := range existing {
		byID[scope.ID] = scope
	}
	var writes []mongo.WriteModel
	for _, scope := range scopes {
		if old, ok := byID[scope.ID]; ok {
			if old != scope.configScope {
				return fmt.Errorf("configuration scope %q is deleted or has an inconsistent parent", scope.ID)
			}
			continue
		}
		writes = append(writes, mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": scope.ID}).
			SetUpdate(bson.M{"$setOnInsert": scope.configScope}).SetUpsert(true))
	}
	if len(writes) != 0 {
		_, err = t.scopes.BulkWrite(t.ctx, writes)
		if mongo.IsDuplicateKeyError(err) {
			return errNamespaceRace
		}
	}
	return err
}

func (t *transaction) activeFragments(application string) (map[fragmentKey]configFragment, error) {
	cursor, err := t.fragments.Find(t.ctx, bson.M{"application_id": application, "is_deleted": false})
	if err != nil {
		return nil, err
	}
	var fragments []configFragment
	if err := cursor.All(t.ctx, &fragments); err != nil {
		return nil, err
	}
	result := make(map[fragmentKey]configFragment, len(fragments))
	for _, fragment := range fragments {
		fragment.Data = nativeValue(fragment.Data)
		fragment.Global = nativeValue(fragment.Global)
		result[fragment.key()] = fragment
	}
	return result, nil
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
		return store.Revision{}, store.ErrMissing
	}
	if err != nil {
		return store.Revision{}, err
	}
	if record.Source == nil {
		return record.render()
	}
	document := nativeDocument(record.Source)
	fragments, err := t.activeFragments(app)
	if err != nil {
		return store.Revision{}, err
	}
	global := asMap(asMap(document["overrides"])["global"])
	for name, field := range asMap(document["schema"]) {
		fragment, ok := fragments[fragmentKey{"default", name}]
		if !ok {
			return store.Revision{}, fmt.Errorf("missing default configuration fragment %q", name)
		}
		asMap(field)["default"] = fragment.Data
		delete(global, name)
		if fragment.HasGlobal {
			if global == nil {
				return store.Revision{}, fmt.Errorf("missing global override declaration for fragment %q", name)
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
		return fmt.Errorf("%w: %v", store.ErrInvalidStorage, err)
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
