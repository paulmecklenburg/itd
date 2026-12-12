package api

import (
	"context"

	"go.elara.ws/itd/internal/rpc"
)

// Connect connects itd to an InfiniTime watch, optionally targeting a specific MAC address.
func (c *Client) Connect(ctx context.Context, address string) (string, error) {
	res, err := c.client.Connect(ctx, &rpc.ConnectRequest{Address: address})
	if err != nil {
		return "", err
	}
	return res.GetValue(), nil
}

// Disconnect disconnects itd from the currently connected InfiniTime watch and pauses auto-reconnect.
func (c *Client) Disconnect(ctx context.Context) (string, error) {
	res, err := c.client.Disconnect(ctx, &rpc.Empty{})
	if err != nil {
		return "", err
	}
	return res.GetValue(), nil
}

// Pause disconnects any active watch and suppresses itd's auto-reconnect and BlueZ auto-attach
// until Resume is called.
func (c *Client) Pause(ctx context.Context) error {
	_, err := c.client.Pause(ctx, &rpc.Empty{})
	return err
}

// Resume re-enables itd's BlueZ connection watcher and auto-reconnect after Pause.
func (c *Client) Resume(ctx context.Context) error {
	_, err := c.client.Resume(ctx, &rpc.Empty{})
	return err
}
