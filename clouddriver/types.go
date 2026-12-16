package clouddriver

import (
	"context"
	"fmt"
)

// Type is one resource type the driver describes.
type Type struct {
	// Type is the driver's name for it, such as AWS::EC2::VPC or compute.googleapis.com/Network.
	Type string `json:"type"`
	// ScopeKinds are the kinds of scope its resources live in: global, region or zone.
	ScopeKinds []string `json:"scopeKinds"`
	Methods    []string `json:"methods"`
	// Taggable reports whether its resources carry tags, or labels on Google Cloud.
	Taggable bool `json:"taggable"`
}

// Types describes every type the driver knows.
func (d *Client) Types(ctx context.Context) ([]Type, error) {
	var result struct {
		Types []Type `json:"types"`
	}
	if err := d.call(ctx, "types", map[string]any{}, &result); err != nil {
		return nil, fmt.Errorf("asking the cloud driver for its types: %w", err)
	}
	return result.Types, nil
}
