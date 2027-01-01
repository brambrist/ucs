# Source schema

A UCS source document describes one application: a schema of typed keys with defaults, and overrides for scopes. Every publication stores one document, and every read resolves one. This page is the reference of the document format. [Resolution](../explanation/resolution.md) explains how the overrides combine into a result.

The running example is `testdata/checkout.yaml` in the repository, the same document the [Quickstart](../getting-started/quickstart.md) publishes.

## Document rules

A source document is one YAML mapping. UCS accepts it when it satisfies all of these:

- It's exactly one YAML document. A second document, after `---`, is rejected.
- Every key is a string, and no key appears twice in one mapping.
- Nesting is at most 64 levels deep, counting mappings and sequences.
- The size is at most 16 MiB.
- Aliases aren't supported. Write the value out where it's used; UCS rejects an alias.
- Every field is known to the schema below. An unknown field is rejected, not ignored.

A rejected document fails with `source.ErrInvalidSource`. The error names the path and the line of the first fault:

```console
$ bin/ucsctl upload bad.yaml --create
ucsctl: upload requires valid UCS source YAML: invalid source document: line 5: schema.http: object default must match child defaults
```

## Top-level keys

| Key           | Required | Contents                                                                            |
| ------------- | -------- | ----------------------------------------------------------------------------------- |
| `apiVersion`  | Yes      | Must be `ucs/v1`.                                                                   |
| `application` | Yes      | The application name: nonempty, neither `.` nor `..`, and no slash.                 |
| `schema`      | Yes      | A mapping of top-level keys to fields.                                              |
| `overrides`   | No       | The explicit values per scope. Without it, every selector resolves to the defaults. |

No other key is allowed at the top level.

## Field keys

Each entry under `schema`, and under `properties` of an object, is a field. These are the keys a field may have:

| Key           | Applies to  | Required | Contents                                                                                                          |
| ------------- | ----------- | -------- | ----------------------------------------------------------------------------------------------------------------- |
| `type`        | Every field | Yes      | One of the types in the next table.                                                                               |
| `default`     | Every field | Yes      | The value a selector gets when no scope overrides the key. For an object, the mapping of its children's defaults. |
| `description` | Every field | No       | A string. UCS stores it and returns it with the source. It never reaches a resolved configuration.                |
| `properties`  | `object`    | Yes      | The named child fields. No other key is allowed inside an object value.                                           |
| `class`       | Leaves only | Yes      | `business` or `system`. Grants refer to it.                                                                       |
| `items`       | `array`     | Yes      | A mapping with one key, `type`, naming the item type.                                                             |
| `nullable`    | Leaves only | No       | `true` allows `null` as the default and as a full-source override.                                                |

A leaf is a field of any type other than `object`. `class` on an object is an error, and so is `properties` on a leaf.

## Types

| Type      | Accepts                                                | Notes                                                                                   |
| --------- | ------------------------------------------------------ | --------------------------------------------------------------------------------------- |
| `object`  | A mapping with a value for any subset of `properties`. | Merges recursively: an override may name some properties and leave the rest to inherit. |
| `array`   | A sequence whose items all fit the item type.          | Replaced as a whole. An override never merges into a sequence.                          |
| `boolean` | `true` or `false`.                                     | `false` is a value, not an absence.                                                     |
| `string`  | A string.                                              |                                                                                         |
| `integer` | An integer.                                            |                                                                                         |
| `number`  | An integer or a float.                                 | Always resolves to a float: `30`, `30.0`, and `3e1` all give `30.0`.                    |

An `array` takes one more item type: `any`, for a sequence of mixed YAML values, nested ones included. `any` isn't allowed as the type of a field.

## Validation messages

These are the messages you meet most often. Each comes after `invalid source document: line N: path:` and a space:

| Message                                                                                   | Cause                                                                     |
| ----------------------------------------------------------------------------------------- | ------------------------------------------------------------------------- |
| `expected ucs/v1, found null`                                                             | `apiVersion` is missing or has another value.                             |
| `missing default`                                                                         | A field has no `default`.                                                 |
| `object default must match child defaults`                                                | An object's `default` differs from the defaults its `properties` declare. |
| `class belongs on leaves`                                                                 | An object field carries a `class`.                                        |
| `expected system or business, found null`                                                 | A leaf has no `class`, or another value.                                  |
| `items requires an array`                                                                 | `items` on a field that isn't an `array`.                                 |
| `properties requires an object`                                                           | `properties` on a leaf.                                                   |
| `nullable must be a boolean on a parameter`                                               | `nullable` on an object, or with a non-boolean value.                     |
| `unknown property`                                                                        | A value names a property the object doesn't declare.                      |
| `expected integer, found a string`                                                        | A value doesn't fit the declared type.                                    |
| `unexpected key, allowed: type, default, description, properties, class, items, nullable` | A field carries a key it doesn't support.                                 |
| `duplicate key`                                                                           | A mapping has one key twice.                                              |
| `nesting deeper than 64 levels`                                                           | The document nests too deeply.                                            |
| `expected exactly one YAML document`                                                      | A second document follows the first.                                      |

## Overrides

`overrides` holds the explicit values by scope. Four keys are allowed:

| Key      | Shape                                   | Scope it sets                                                |
| -------- | --------------------------------------- | ------------------------------------------------------------ |
| `global` | Values, by key.                         | Every selector of the application.                           |
| `zones`  | `zones.<zone>`: values.                 | The zone, for selectors without a `dc`, and the hosts in it. |
| `hosts`  | `hosts.<zone>.<host>`: values.          | One host.                                                    |
| `dcs`    | `dcs.<dc>`: `values`, `zones`, `hosts`. | A DC, with its own zones and hosts.                          |

The three shapes under a DC mirror the three above it: `dcs.<dc>.values` sets the DC, `dcs.<dc>.zones.<zone>` a zone inside it, and `dcs.<dc>.hosts.<zone>.<host>` a host inside that zone. A selector with a `dc` reads the DC's zones and hosts. A selector without `dc` reads the application-level `zones` and `hosts`.

An override names keys of the schema and nothing else. The values pass the same type check as defaults, and an object override may name any subset of its properties. Three rules complete the picture:

- Only what you write is stored. Nothing is copied from a wider scope into a narrower one.
- An explicit `false`, `0`, an empty string, or an empty array is a value. It overrides whatever the scope above set.
- `null` is allowed only for a parameter with `nullable: true`.

A `null` in an override patch means something else: it removes the override at that node and restores inheritance. [Administer with ucsctl](../how-to/administer-with-ucsctl.md#edit-overrides-in-place) shows the patch.

## Selectors

A selector picks one scope to resolve: an application, an optional DC, an optional zone in that DC, and an optional host in that zone. Two rules apply:

- A host requires its zone. `host` without `zone` is an invalid selector.
- Names compare exactly. A selector with a zone the source doesn't declare is valid, and resolves to the values of the scope above.

## The example document

`testdata/checkout.yaml` declares two objects and three overrides:

```yaml
apiVersion: ucs/v1
application: checkout
schema:
  http:
    type: object
    description: Settings for outgoing requests
    default: {timeoutMs: 1000, retries: 1}
    properties:
      retries:
        type: integer
        class: system
        default: 1
      timeoutMs:
        type: integer
        class: system
        description: Request deadline in milliseconds
        default: 1000
  features:
    type: object
    default: {coupons: false}
    properties:
      coupons:
        type: boolean
        class: business
        default: false
overrides:
  global:
    features: {coupons: true}
  zones:
    dc1:
      http: {timeoutMs: 750, retries: 3}
  hosts:
    dc1:
      worker-01:
        http: {timeoutMs: 500}
```

Note how the `http` object repeats its children's defaults in its own `default`. The `worker-01` override names one property of `http`, and the other one, `retries`, comes from the zone.

## Property paths

The parameter routes of the administration API and `Snapshot.Lookup` in Go address one parameter with a property path:

| Path                           | Addresses                                    |
| ------------------------------ | -------------------------------------------- |
| `http.timeoutMs`               | A nested key.                                |
| `application.tags[0]`          | The first element of a sequence, zero-based. |
| `application["logging.level"]` | A key that contains a dot.                   |

URL-encode the path when it travels in a query string.

## Limits

| Limit            | Value  | Where it's enforced                                                  |
| ---------------- | ------ | -------------------------------------------------------------------- |
| Document size    | 16 MiB | `source.MaxSourceBytes`, on upload, on download, and in the archive. |
| Nesting depth    | 64     | `maxDepth` in the `source` package.                                  |
| Stored BSON size | 16 MiB | The MongoDB document limit, checked before a write.                  |
