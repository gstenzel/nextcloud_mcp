package tool

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const approvalField = "human_has_given_approval"

// Definition declares the public schema and the server-side policy metadata.
type Definition struct {
	Name, App, Description                                              string
	ReadOnly, Destructive, Idempotent, Approval, NeedsWriteVerification bool
	InputSchema, OutputSchema                                           *jsonschema.Schema
	Handle                                                              func(context.Context, *nextcloud.Session, json.RawMessage) (any, error)
}

// New derives closed object schemas for the domain handler.
func New[I, O any](definition Definition, handler func(context.Context, *nextcloud.Session, I) (O, error)) Definition {
	definition.InputSchema = schemaFor[I](definition.InputSchema)
	definition.OutputSchema = schemaFor[O](definition.OutputSchema)
	if definition.Approval {
		required := any(true)
		approval := definition.InputSchema.Properties[approvalField]
		if approval == nil {
			panic("approval tool must declare human_has_given_approval")
		}
		if !slices.Contains(definition.InputSchema.Required, approvalField) {
			definition.InputSchema.Required = append(definition.InputSchema.Required, approvalField)
		}
		approval.Const = &required
		approval.Description = "Set true only when the human explicitly confirmed this specific action."
		definition.Description += " Requires explicit human confirmation for this action."
	}
	definition.Handle = func(ctx context.Context, session *nextcloud.Session, raw json.RawMessage) (any, error) {
		var input I
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, nextcloud.InvalidArgument
		}
		return handler(ctx, session, input)
	}
	return definition
}

func schemaFor[T any](schema *jsonschema.Schema) *jsonschema.Schema {
	if schema != nil {
		return schema
	}
	schema, err := jsonschema.For[T](nil)
	if err != nil || schema.Type != "object" {
		panic("tool inputs and outputs must have object schemas")
	}
	return schema
}
