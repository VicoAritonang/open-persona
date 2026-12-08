package openpersona

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DateToolOptions configures NewDateTool.
type DateToolOptions struct {
	// Name of the tool (default "date_calc").
	Name string
	// Holidays are non-working days besides the weekend, as "2006-01-02"
	// (public holidays, collective leave).
	Holidays []string
	// Weekend lists the non-working weekdays (default Saturday and Sunday).
	Weekend []time.Weekday
	// Today returns the current date, for "today" and a missing date
	// (default time.Now).
	Today func() time.Time
}

var dateSchema = json.RawMessage(`{"type":"object","properties":{` +
	`"op":{"type":"string","enum":["add","between","info"],"description":"add: shift a date by an amount; between: count the days from date to to; info: the weekday of a date and whether it is a working day"},` +
	`"date":{"type":"string","description":"Start date, YYYY-MM-DD (default: today)"},` +
	`"amount":{"type":"integer","description":"For add: how many units (negative goes back)"},` +
	`"unit":{"type":"string","enum":["days","business_days","weeks","months","years"],"description":"For add (default days)"},` +
	`"to":{"type":"string","description":"For between: end date, YYYY-MM-DD"}},"required":["op"]}`)

// NewDateTool returns a tool that does date arithmetic for an agent's
// model: deadlines in calendar or business days (skipping weekends and the
// given holidays), weeks, months and years, the days between two dates,
// and weekdays. Models count dates unreliably ("14 business days from 10
// August" across a public holiday); a professional persona's deadlines
// should come from a tool.
//
// Business days are counted from the day after the start date. Adding
// months or years keeps the day of the month, or takes the month's last
// day when it is shorter (31 January + 1 month = 28 or 29 February).
func NewDateTool(opt DateToolOptions) (*Tool, error) {
	name := opt.Name
	if name == "" {
		name = "date_calc"
	}
	cal := calendar{holidays: map[string]bool{}, weekend: map[time.Weekday]bool{}, today: opt.Today}
	for _, h := range opt.Holidays {
		d, err := time.Parse("2006-01-02", strings.TrimSpace(h))
		if err != nil {
			return nil, fmt.Errorf("openpersona: date tool: holiday %q: use YYYY-MM-DD", h)
		}
		cal.holidays[d.Format("2006-01-02")] = true
	}
	weekend := opt.Weekend
	if weekend == nil {
		weekend = []time.Weekday{time.Saturday, time.Sunday}
	}
	for _, d := range weekend {
		cal.weekend[d] = true
	}
	if cal.today == nil {
		cal.today = time.Now
	}
	desc := "Calculate dates exactly: add calendar days, business days (skipping weekends and holidays), weeks, months or years to a date; " +
		"count the calendar and business days between two dates; or tell a date's weekday. Use it for every deadline instead of counting yourself."
	if len(cal.holidays) > 0 {
		desc += fmt.Sprintf(" It knows %d holidays.", len(cal.holidays))
	}
	return &Tool{Name: name, Description: desc, Parameters: dateSchema, run: cal.call}, nil
}

type calendar struct {
	holidays map[string]bool
	weekend  map[time.Weekday]bool
	today    func() time.Time
}

func (c calendar) working(d time.Time) bool {
	return !c.weekend[d.Weekday()] && !c.holidays[d.Format("2006-01-02")]
}

func (c calendar) describe(d time.Time) string {
	s := d.Format("2006-01-02") + " (" + d.Weekday().String()
	switch {
	case c.holidays[d.Format("2006-01-02")]:
		s += ", holiday"
	case c.weekend[d.Weekday()]:
		s += ", weekend"
	}
	return s + ")"
}

func (c calendar) parse(s string) (time.Time, error) {
	if s = strings.TrimSpace(s); s == "" || strings.EqualFold(s, "today") {
		t := c.today()
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), nil
	}
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("bad date %q: use YYYY-MM-DD", s)
	}
	return d, nil
}

// addMonths shifts d by n months, clamping to the end of a shorter month.
func addMonths(d time.Time, n int) time.Time {
	first := time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, n, 0)
	last := first.AddDate(0, 1, -1).Day()
	return time.Date(first.Year(), first.Month(), min(d.Day(), last), 0, 0, 0, 0, time.UTC)
}

func (c calendar) call(_ context.Context, arguments json.RawMessage) (string, error) {
	var a struct {
		Op     string `json:"op"`
		Date   string `json:"date"`
		Amount int    `json:"amount"`
		Unit   string `json:"unit"`
		To     string `json:"to"`
	}
	if err := json.Unmarshal(arguments, &a); err != nil {
		return "", fmt.Errorf("date tool: bad arguments: %w", err)
	}
	start, err := c.parse(a.Date)
	if err != nil {
		return "", err
	}
	switch a.Op {
	case "info":
		state := "a working day"
		if !c.working(start) {
			state = "not a working day"
		}
		return fmt.Sprintf("%s is %s.", c.describe(start), state), nil
	case "between":
		end, err := c.parse(a.To)
		if err != nil {
			return "", err
		}
		days := int(end.Sub(start).Hours() / 24)
		step := 1
		if days < 0 {
			step = -1
		}
		business := 0
		for d := start; !d.Equal(end); {
			d = d.AddDate(0, 0, step)
			if c.working(d) {
				business += step
			}
		}
		return fmt.Sprintf("From %s to %s: %d calendar days, %d business days (the start day not counted).",
			c.describe(start), c.describe(end), days, business), nil
	case "add":
		unit := a.Unit
		if unit == "" {
			unit = "days"
		}
		var end time.Time
		note := ""
		switch unit {
		case "days":
			end = start.AddDate(0, 0, a.Amount)
		case "weeks":
			end = start.AddDate(0, 0, 7*a.Amount)
		case "months":
			end = addMonths(start, a.Amount)
		case "years":
			end = addMonths(start, 12*a.Amount)
		case "business_days":
			step, left := 1, a.Amount
			if left < 0 {
				step, left = -1, -left
			}
			var skipped []string
			end = start
			for left > 0 {
				end = end.AddDate(0, 0, step)
				if c.working(end) {
					left--
				} else {
					skipped = append(skipped, c.describe(end))
				}
			}
			if len(skipped) > 0 {
				note = " Skipped non-working days: " + strings.Join(skipped, ", ") + "."
			}
		default:
			return "", errors.New("date tool: unit must be days, business_days, weeks, months or years")
		}
		return fmt.Sprintf("%s %+d %s = %s.%s", c.describe(start), a.Amount, strings.ReplaceAll(unit, "_", " "), c.describe(end), note), nil
	}
	return "", errors.New(`date tool: op must be "add", "between" or "info"`)
}
