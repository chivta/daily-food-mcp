package dailyfood

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

const (
	baseURL    = "https://my.dailyfood.com.ua"
	cookieName = "__Secure-better-auth.session_token"
	mealLunch  = "lunch"
	timezone   = "Europe/Kyiv"
	dateLayout = "2006-01-02"

	actionOrderDayDetails = "orderDayDetails"
	actionPlaceOrder      = "placeOrder"
	actionUpdateOrder     = "updateOrder"
	actionCancelOrder     = "cancelOrder"
	actionRepeatWeek      = "repeatWeek"

	markOrdered = "ordered"

	componentDayStrip   = "DayStrip"
	componentDayPlanner = "DayPlanner"

	loginPathPrefix      = "/login"
	actionNotFoundHeader = "x-nextjs-action-not-found"
	actionPath           = "/"
	flightContentType    = "text/x-component"
	actionContentType    = "text/plain;charset=UTF-8"
	defaultItemQuantity  = 1
)

var (
	ErrSessionExpired = errors.New("session expired: DAILYFOOD_SESSION_TOKEN needs a fresh __Secure-better-auth.session_token cookie value")

	chunkURLPattern = regexp.MustCompile(`/_next/static/chunks/[^"'\\\s]+\.js`)
	actionPattern   = regexp.MustCompile(`createServerReference\)\("([0-9a-f]+)",[^)]*"(\w+)"\)`)
)

// ActionError is a server action answering {ok: false}.
type ActionError struct {
	Code    string
	Details any
}

func (e *ActionError) Error() string {
	if e.Details == nil {
		return e.Code
	}

	details, _ := json.Marshal(e.Details)

	return fmt.Sprintf("%s: %s", e.Code, details)
}

// Item is one dish of an order. GarnishID is empty for a dish without garnish.
type Item struct {
	DishID    string `json:"dishId"`
	GarnishID string `json:"garnishId,omitempty"`
}

type Client struct {
	token string
	http  *http.Client
	kyiv  *time.Location

	mu      sync.Mutex
	actions map[string]string
}

func New(token string, httpClient *http.Client) (*Client, error) {
	kyiv, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone %s: %w", timezone, err)
	}

	noRedirect := *httpClient
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &Client{token: token, http: &noRedirect, kyiv: kyiv}, nil
}

// Week returns this week's days and, once it opens, next week's. Ordered days
// carry their meals.
func (c *Client) Week(ctx context.Context) (map[string]any, error) {
	today := time.Now().In(c.kyiv).Format(dateLayout)

	flight, err := c.fetchDay(ctx, today)
	if err != nil {
		return nil, err
	}

	props, _ := flight.Props(componentDayStrip)

	var days []any

	weeks, _ := props["weeks"].([]any)
	for _, week := range weeks {
		weekDays, _ := week.([]any)
		for _, item := range weekDays {
			day, ok := item.(map[string]any)
			if !ok {
				continue
			}

			if day["mark"] == markOrdered {
				details, err := c.callAction(ctx, actionOrderDayDetails, map[string]any{"date": day["date"]})
				if err != nil {
					return nil, fmt.Errorf("day %v: %w", day["date"], err)
				}

				detailsMap, _ := details.(map[string]any)
				day["meals"] = detailsMap["meals"]
			}

			days = append(days, day)
		}
	}

	return map[string]any{"days": days}, nil
}

// Day returns the DayPlanner day as the site sends it, or available: false with
// the page's notice when the date can't be ordered.
func (c *Client) Day(ctx context.Context, date string) (map[string]any, error) {
	flight, err := c.fetchDay(ctx, date)
	if err != nil {
		return nil, err
	}

	props, ok := flight.Props(componentDayPlanner)
	if !ok {
		return map[string]any{"date": date, "available": false, "notice": flight.Notice()}, nil
	}

	day, _ := props["day"].(map[string]any)

	return day, nil
}

// PlaceOrder orders items for date, replacing an existing order, or a random
// lunch of randomType when items is empty.
func (c *Client) PlaceOrder(ctx context.Context, date string, items []Item, randomType string) (any, error) {
	day, err := c.Day(ctx, date)
	if err != nil {
		return nil, err
	}

	if day["available"] == false {
		return nil, fmt.Errorf("day %s can't be ordered: %v", date, day["notice"])
	}

	wireItems := make([]map[string]any, 0, len(items))
	for _, item := range items {
		var garnishID any
		if item.GarnishID != "" {
			garnishID = item.GarnishID
		}

		wireItems = append(wireItems, map[string]any{
			"dishId":    item.DishID,
			"garnishId": garnishID,
			"quantity":  defaultItemQuantity,
		})
	}

	orderID := orderIDOf(day)
	if len(items) > 0 && orderID != "" {
		return c.callAction(ctx, actionUpdateOrder, map[string]any{"orderId": orderID, "items": wireItems})
	}

	args := map[string]any{"date": date, "meal": mealLunch, "items": wireItems}
	if randomType != "" {
		args["randomType"] = randomType
	}

	return c.callAction(ctx, actionPlaceOrder, args)
}

func (c *Client) CancelOrder(ctx context.Context, date string) (any, error) {
	day, err := c.Day(ctx, date)
	if err != nil {
		return nil, err
	}

	orderID := orderIDOf(day)
	if orderID == "" {
		return nil, fmt.Errorf("day %s has no order to cancel", date)
	}

	return c.callAction(ctx, actionCancelOrder, map[string]any{"orderId": orderID})
}

func (c *Client) RepeatWeek(ctx context.Context) (any, error) {
	return c.callAction(ctx, actionRepeatWeek)
}

func orderIDOf(day map[string]any) string {
	state, _ := day["state"].(map[string]any)
	order, _ := state["order"].(map[string]any)
	id, _ := order["id"].(string)

	return id
}

func (c *Client) fetchDay(ctx context.Context, date string) (*Flight, error) {
	// Next validates ?_rsc against a hash of the router headers; with none sent
	// the expected value is empty, and any other value redirects to ?_rsc.
	path := "/day/" + url.PathEscape(date) + "?_rsc"

	resp, err := c.do(ctx, http.MethodGet, path, map[string]string{"RSC": "1"}, nil)
	if err != nil {
		return nil, fmt.Errorf("day %s: %w", date, err)
	}

	if resp.status != http.StatusOK {
		return nil, fmt.Errorf("day %s: unexpected status %d", date, resp.status)
	}

	flight, err := ParseFlight(resp.body)
	if err != nil {
		return nil, fmt.Errorf("day %s: parse flight: %w", date, err)
	}

	if strings.HasPrefix(flight.Redirect(), loginPathPrefix) {
		return nil, ErrSessionExpired
	}

	return flight, nil
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func (c *Client) do(ctx context.Context, method, path string, header map[string]string, body []byte) (*response, error) {
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build %s %s request: %w", method, path, err)
	}

	req.AddCookie(&http.Cookie{Name: cookieName, Value: c.token})
	for key, value := range header {
		req.Header.Set(key, value)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if strings.HasPrefix(resp.Header.Get("Location"), loginPathPrefix) {
		return nil, ErrSessionExpired
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s %s: %w", method, path, err)
	}

	return &response{status: resp.StatusCode, header: resp.Header, body: data}, nil
}

// callAction runs a server action and returns its data. A stale action id is
// rediscovered once.
func (c *Client) callAction(ctx context.Context, name string, args ...any) (any, error) {
	body, err := json.Marshal(append([]any{}, args...))
	if err != nil {
		return nil, fmt.Errorf("action %s: marshal arguments: %w", name, err)
	}

	id, err := c.actionID(ctx, name, "")
	if err != nil {
		return nil, err
	}

	resp, err := c.postAction(ctx, id, body)
	if err != nil {
		return nil, fmt.Errorf("action %s: %w", name, err)
	}

	if resp.status == http.StatusConflict && resp.header.Get(actionNotFoundHeader) != "" {
		id, err = c.actionID(ctx, name, id)
		if err != nil {
			return nil, err
		}

		resp, err = c.postAction(ctx, id, body)
		if err != nil {
			return nil, fmt.Errorf("action %s: %w", name, err)
		}
	}

	if resp.status != http.StatusOK {
		return nil, fmt.Errorf("action %s: unexpected status %d", name, resp.status)
	}

	flight, err := ParseFlight(resp.body)
	if err != nil {
		return nil, fmt.Errorf("action %s: parse flight: %w", name, err)
	}

	result, err := flight.Result()
	if err != nil {
		return nil, fmt.Errorf("action %s: %w", name, err)
	}

	envelope, _ := result.(map[string]any)
	if envelope["ok"] != true {
		code, _ := envelope["code"].(string)
		details := envelope["details"]
		if details == nil {
			details = envelope["fields"]
		}

		return nil, fmt.Errorf("action %s: %w", name, &ActionError{Code: code, Details: details})
	}

	return envelope["data"], nil
}

func (c *Client) postAction(ctx context.Context, id string, body []byte) (*response, error) {
	return c.do(ctx, http.MethodPost, actionPath, map[string]string{
		"Next-Action":  id,
		"Accept":       flightContentType,
		"Content-Type": actionContentType,
	}, body)
}

// actionID returns the cached id of the action, discovering all ids first when
// there are none or when stale is the id the site just rejected.
func (c *Client) actionID(ctx context.Context, name, stale string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.actions == nil || (stale != "" && c.actions[name] == stale) {
		actions, err := c.discoverActions(ctx)
		if err != nil {
			return "", err
		}

		c.actions = actions
	}

	id, ok := c.actions[name]
	if !ok {
		return "", fmt.Errorf("server action %s not found in the site's scripts", name)
	}

	return id, nil
}

// discoverActions reads the action ids out of the JS chunks the home page and
// today's day page load.
func (c *Client) discoverActions(ctx context.Context) (map[string]string, error) {
	today := time.Now().In(c.kyiv).Format(dateLayout)

	chunks := map[string]bool{}
	for _, path := range []string{"/", "/day/" + today} {
		resp, err := c.do(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("discover actions: %w", err)
		}

		if resp.status != http.StatusOK {
			return nil, fmt.Errorf("discover actions: %s: unexpected status %d", path, resp.status)
		}

		for _, chunk := range chunkURLPattern.FindAll(resp.body, -1) {
			chunks[string(chunk)] = true
		}
	}

	actions := map[string]string{}
	for chunk := range chunks {
		resp, err := c.do(ctx, http.MethodGet, chunk, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("discover actions: %w", err)
		}

		if resp.status != http.StatusOK {
			return nil, fmt.Errorf("discover actions: %s: unexpected status %d", chunk, resp.status)
		}

		for _, match := range actionPattern.FindAllSubmatch(resp.body, -1) {
			actions[string(match[2])] = string(match[1])
		}
	}

	return actions, nil
}
