package client

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// Reference holds the interchangeable identifiers of a single Kanidm entry.
type Reference struct {
	UUID string
	SPN  string
	Name string
}

// Matches reports whether identifier (a UUID, SPN or short name) names this entry.
func (r *Reference) Matches(identifier string) bool {
	if identifier == "" {
		return false
	}

	return strings.EqualFold(identifier, r.UUID) ||
		strings.EqualFold(identifier, r.SPN) ||
		strings.EqualFold(identifier, r.Name)
}

// ResolveReference looks up the entry named by identifier, which may be a UUID,
// SPN or short name. It returns ErrNotFound if no group, service account or
// person that is visible to the caller matches.
func (c *Client) ResolveReference(ctx context.Context, identifier string) (*Reference, error) {
	for _, kind := range []string{"group", "service_account", "person"} {
		entry, err := c.getEntry(ctx, "/v1/"+kind+"/"+url.PathEscape(identifier))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}

		return &Reference{
			UUID: entry.GetString("uuid"),
			SPN:  entry.GetString("spn"),
			Name: entry.GetString("name"),
		}, nil
	}

	return nil, ErrNotFound
}
