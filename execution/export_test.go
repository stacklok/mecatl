package execution

import "google.golang.org/grpc"

// Connection exposes c's connection to the command conformance suite only.
func Connection(c *Client) grpc.ClientConnInterface { return c.client }
