// Package deliverylist carries the PlyDeliveryList@1 schema for tests that
// check ply delivery list against it.
package deliverylist

import _ "embed"

//go:embed ply-delivery-list-v1.schema.json
var Schema []byte
