package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/chivta/daily-food-mcp/internal/dailyfood"
)

const (
	serverName    = "daily-food-mcp"
	serverVersion = "0.1.0"
	tokenEnv      = "DAILYFOOD_SESSION_TOKEN"
	httpTimeout   = 30 * time.Second
)

var randomTypes = []string{"meat", "fish", "veg"}

type noInput struct{}

type dateInput struct {
	Date string `json:"date"`
}

type placeOrderInput struct {
	Date       string           `json:"date"`
	Items      []dailyfood.Item `json:"items,omitempty"`
	RandomType string           `json:"randomType,omitempty"`
}

func main() {
	token := os.Getenv(tokenEnv)
	if token == "" {
		fmt.Fprintf(os.Stderr, "config error: %s is empty\n", tokenEnv)
		os.Exit(1)
	}

	client, err := dailyfood.New(token, &http.Client{Timeout: httpTimeout})
	if err != nil {
		fmt.Fprintf(os.Stderr, "create client: %v\n", err)
		os.Exit(1)
	}

	server := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: serverVersion}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_week",
		Description: "This week's lunch days, plus next week's once it opens on Thursday. For each workday: whether it is past, today, or has no delivery (off), and for ordered days the dishes (with garnish, nutrition, composition, allergens) or the random lunch type. Dates are YYYY-MM-DD in Europe/Kyiv.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ noInput) (*mcp.CallToolResult, any, error) {
		week, err := client.Week(ctx)

		return nil, week, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_day",
		Description: "Lunch ordering state and menu for one date (YYYY-MM-DD): state.status, state.cutoff (last moment to pick or change dishes), state.close (last moment to cancel or order a random lunch), state.randomAvailable, the current order in state.order, every orderable dish grouped by category with its garnishes, nutrition and allergens, and composition (limit is the max dishes per lunch; rules restrict which categories combine). When the date can't be ordered, returns available: false with the site's notice.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input dateInput) (*mcp.CallToolResult, any, error) {
		day, err := client.Day(ctx, input.Date)

		return nil, day, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "place_order",
		Description: "Order lunch for a date. Pass items to order exactly those dishes (an existing order for the date is replaced by them), or randomType (meat, fish or veg) for a random lunch, which is the only option between state.cutoff and state.close. Take dishId and garnishId from get_day; a dish with needsGarnish requires a garnishId.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input placeOrderInput) (*mcp.CallToolResult, any, error) {
		if (len(input.Items) > 0) == (input.RandomType != "") {
			return nil, nil, errors.New("pass exactly one of items and randomType")
		}

		if input.RandomType != "" && !slices.Contains(randomTypes, input.RandomType) {
			return nil, nil, fmt.Errorf("randomType must be one of %v", randomTypes)
		}

		order, err := client.PlaceOrder(ctx, input.Date, input.Items, input.RandomType)

		return nil, order, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cancel_order",
		Description: "Cancel the lunch ordered for a date (YYYY-MM-DD). Possible until the day's state.close.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input dateInput) (*mcp.CallToolResult, any, error) {
		cancelled, err := client.CancelOrder(ctx, input.Date)

		return nil, cancelled, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "repeat_week",
		Description: "Copy this week's lunch orders to the same weekdays next week. Days that already have an order, random lunches and dishes no longer on the menu are skipped and listed in the result.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ noInput) (*mcp.CallToolResult, any, error) {
		repeated, err := client.RepeatWeek(ctx)

		return nil, repeated, err
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	err = server.Run(ctx, &mcp.StdioTransport{})
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "%s exited with an error: %v\n", serverName, err)
		os.Exit(1)
	}
}
