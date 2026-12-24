package main

import (
	"fmt"
	"strings"

	flags "github.com/jessevdk/go-flags"
	"github.com/samuelncui/yatm/entity"
)

type mediaSeriesCreateCommand struct {
	runtime       *runtime
	Name          string `long:"name" required:"yes" description:"Series name"`
	K             uint32 `long:"k" default:"4" description:"Data shards per parity group"`
	M             uint32 `long:"m" default:"2" description:"Parity shards per parity group"`
	CapacityBytes int64  `long:"capacity-bytes" required:"yes" description:"Estimated capacity of each member in bytes; the shard size is capacity / (k + m), rounded down to a multiple of 1 MiB"`
}

type mediaSeriesListCommand struct {
	runtime  *runtime
	Query    string `long:"query" description:"Literal series name substring"`
	Limit    *int64 `long:"limit" description:"Maximum results in this page"`
	BeforeID *int64 `long:"before-id" description:"Continue the newest-first order after this ID"`
	OpenOnly bool   `long:"open" description:"Leave out the closed series"`
}

type mediaSeriesShowCommand struct {
	runtime *runtime
	Args    fileIDArgs `positional-args:"yes"`
}

type mediaSeriesDeleteCommand struct {
	runtime *runtime
	Args    fileIDArgs `positional-args:"yes"`
}

func registerMediaSeriesCommands(media *flags.Command, commandRuntime *runtime) error {
	group, err := addGroup(media, "series", "Create, inspect and delete Media series")
	if err != nil {
		return err
	}
	return addCommands(group,
		commandSpec{name: "create", description: "Create a Media series", handler: &mediaSeriesCreateCommand{runtime: commandRuntime}},
		commandSpec{name: "list", description: "List one page of Media series", handler: &mediaSeriesListCommand{runtime: commandRuntime}},
		commandSpec{name: "show", description: "Show a Media series with its members and scratch use", handler: &mediaSeriesShowCommand{runtime: commandRuntime}},
		commandSpec{name: "delete", description: "Delete a Media series without members", handler: &mediaSeriesDeleteCommand{runtime: commandRuntime}},
	)
}

func (c *mediaSeriesCreateCommand) Execute(_ []string) error {
	// The server checks k and m; the CLI rejects what cannot name or size a series.
	name := strings.TrimSpace(c.Name)
	if name == "" {
		return usageError(fmt.Errorf("Media series name is empty"))
	}
	if c.CapacityBytes <= 0 {
		return usageError(fmt.Errorf("Media series capacity must be positive, value=%d", c.CapacityBytes))
	}

	// Creating a series changes no Media, so it needs no dry run.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.CreateSeriesRequest, entity.CreateSeriesResponse](ctx, c.runtime, entity.MediaService_CreateSeries_FullMethodName,
		&entity.CreateSeriesRequest{Name: name, K: c.K, M: c.M, CapacityBytes: c.CapacityBytes})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *mediaSeriesListCommand) Execute(_ []string) error {
	if err := validateLimit("Media series limit", c.Limit); err != nil {
		return err
	}
	if err := validateLimit("Media series before ID", c.BeforeID); err != nil {
		return err
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.ListSeriesRequest, entity.ListSeriesResponse](ctx, c.runtime, entity.MediaService_ListSeries_FullMethodName,
		&entity.ListSeriesRequest{Query: c.Query, Limit: c.Limit, BeforeId: c.BeforeID, OpenOnly: c.OpenOnly})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *mediaSeriesShowCommand) Execute(_ []string) error {
	if err := positiveID("Media series ID", c.Args.ID); err != nil {
		return err
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.InspectSeriesRequest, entity.InspectSeriesResponse](ctx, c.runtime, entity.MediaService_InspectSeries_FullMethodName,
		&entity.InspectSeriesRequest{Id: c.Args.ID})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *mediaSeriesDeleteCommand) Execute(_ []string) error {
	if err := positiveID("Media series ID", c.Args.ID); err != nil {
		return err
	}

	// Only a series without members goes, and creating it again restores it, so it needs no dry run.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.DeleteSeriesRequest, entity.DeleteSeriesResponse](ctx, c.runtime, entity.MediaService_DeleteSeries_FullMethodName,
		&entity.DeleteSeriesRequest{Id: c.Args.ID})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}
