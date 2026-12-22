package main

import (
	_ "github.com/stacklok/toolhive/pkg/container/docker" // registers Docker
	_ "github.com/stacklok/toolhive/pkg/secrets/clients"  // registers 1Password
)
