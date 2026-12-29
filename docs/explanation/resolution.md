# Resolution

Resolution turns a source document and a selector into one mapping of values. The rule is short: start from the schema defaults, overlay each scope from the widest to the narrowest, and replace every leaf that a scope supplies. This page explains the rule and the properties that follow from it.

The examples use `testdata/checkout.yaml`, the document the [Quickstart](../getting-started/quickstart.md) publishes.

## The layers in order

A selector names up to four scopes. Resolution overlays them from the widest to the narrowest:

```mermaid
flowchart TD
    d[Schema defaults<br/>timeoutMs 1000, retries 1, coupons false] --> g[Global overrides<br/>coupons true]
    g --> dc[DC values<br/>dcs.dc.values]
    dc --> z[Zone values<br/>zone dc1: timeoutMs 750, retries 3]
    z --> h[Host values<br/>host worker-01: timeoutMs 500]
    h --> r[Resolved document<br/>timeoutMs 500, retries 3, coupons true]
```

Each layer is a mapping of values. A layer that the selector doesn't name is empty and changes nothing: the application-wide selector stops after the global layer.

| Layer | Source in the document                                                                     | Selected by           |
| ----- | ------------------------------------------------------------------------------------------ | --------------------- |
| 1     | The `default` of every field in the `schema`.                                              | Always.               |
| 2     | `overrides.global`.                                                                        | Always.               |
| 3     | `overrides.dcs.<dc>.values`.                                                               | `dc` in the selector. |
| 4     | `overrides.dcs.<dc>.zones.<zone>`, or `overrides.zones.<zone>` without a DC.               | `zone`.               |
| 5     | `overrides.dcs.<dc>.hosts.<zone>.<host>`, or `overrides.hosts.<zone>.<host>` without a DC. | `host`.               |

The result contains values only. The schema, with its types and descriptions, stays behind.

## Leaves replace, objects merge

The overlay walks the values recursively. At each node it applies one of three rules:

- A scalar replaces whatever the layer below put there.
- A sequence replaces the whole sequence. Sequences never merge.
- A mapping merges into the mapping below it, key by key.

The third rule is what makes overrides small. `worker-01` overrides `http.timeoutMs` alone, and its `http` mapping has one key. The merge keeps `http.retries` from the zone, because the host never mentioned it.

## Siblings inherit

A consequence of the merge rule: an object override may name any subset of the object's properties, and every property it leaves out comes from the layer below. The host's `http` mapping in the example is `{timeoutMs: 500}`. Resolution takes `retries` from the zone's mapping, `{timeoutMs: 750, retries: 3}`, which in turn takes `coupons` from the global layer.

This holds at every level. An object nested two levels deep keeps every sibling of every overridden leaf.

## Explicit values are values

The overlay distinguishes a key that's absent from a key that's present with a falsy value. Four values override like any other:

- `false`
- `0`
- An empty string
- An empty array

A parameter set to `false` at the host level stays `false`, even when the zone sets it to `true`. The same holds for a default: `features.coupons` defaults to `false` in the example, and only the global override turns it on.

`null` is a value too, but only for a parameter declared with `nullable: true`. Elsewhere, a `null` in a source is a validation error. In an override patch, `null` has a different meaning: it removes the override at that node.

## DC values and the application-level locality

The document can declare zones and hosts in two places: at the top level, under `overrides.zones` and `overrides.hosts`, and inside a DC. The selector's `dc` decides which ones apply:

- With a `dc`, resolution reads the zones and hosts of that DC.
- Without a `dc`, resolution reads the top-level ones.

A zone in one place and a zone with the same name in the other are two different scopes. That's why the storage model keeps the top-level zones under a locality of their own. [Storage model](storage-model.md) shows the two trees.

## Unknown scopes inherit

A selector may name a zone or a host that the document doesn't declare. Such a selector is valid, and its layer is empty, so it resolves to the values of the scope above: an unknown host gets the zone's values, an unknown zone gets the DC's or the global values, and an unknown DC gets the global values. A host in a zone requires the zone to be named, whether it's declared or not.

This is what lets a new host come up with a sensible configuration before anyone overrides anything for it.

## A worked example

Three selectors of the example resolve to three documents:

| Selector                                 | `http.timeoutMs` | `http.retries` | `features.coupons` |
| ---------------------------------------- | ---------------- | -------------- | ------------------ |
| `checkout`                               | 1000             | 1              | true               |
| `checkout`, zone `dc1`                   | 750              | 3              | true               |
| `checkout`, zone `dc1`, host `worker-01` | 500              | 3              | true               |
| `checkout`, zone `dc1`, host `other`     | 750              | 3              | true               |

The first row takes every value from layers 1 and 2. The second replaces both `http` keys at layer 4. The third replaces `timeoutMs` again at layer 5 and inherits `retries` from layer 4. The fourth row is the unknown host: layer 5 is empty, so the zone's values stand.

Change the zone's `retries` to `5`, and the last three rows all show `5`, while the third row keeps `timeoutMs: 500`. A change at a wide scope reaches every narrow scope that doesn't override the key.

## Sequence indices

A sequence is one value: it belongs to the scope that supplied it, and `Lookup` reads an element by a zero-based index, as in `application.tags[0]`. Resolution never indexes into a sequence to override one element. An override of `tags` replaces every element.

## Numbers

A parameter of type `number` always resolves to a float, whatever the document wrote: `30`, `30.0`, and `3e1` give the same value. The YAML output writes a whole-valued float with a decimal point, `30.0`, so that the reader of the document sees a float too. An `integer` parameter stays an integer.

## What resolution doesn't do

Resolution is an overlay of static values. It has no expressions, no computed values, no defaults derived from other values, and no references between applications. Everything a selector resolves to is written in one document, which is what makes a result reproducible from a revision number alone.
