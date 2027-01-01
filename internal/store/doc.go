// Package store defines the revision repository and the transaction contract it
// runs on: validated publication with revision preconditions, tombstones,
// rollback, history retention, and the namespace archive types. The MongoDB
// binding lives in the driver subpackage; head change streams belong to the
// embedded reader.
package store
