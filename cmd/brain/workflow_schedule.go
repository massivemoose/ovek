package main

import (
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/robfig/cron/v3"
)

func compileWorkflowSchedule(spec, zone string) (string, string, cron.Schedule, error) {
	spec = strings.TrimSpace(spec)
	zone = strings.TrimSpace(zone)
	if zone == "" {
		zone = "UTC"
	}
	if zone == "Local" {
		return "", "", nil, errors.New("scheduleTimezone must be an explicit IANA location, not Local")
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return "", "", nil, fmt.Errorf("invalid scheduleTimezone: %w", err)
	}
	if strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=") {
		return "", "", nil, errors.New("set scheduleTimezone separately; embedded TZ/CRON_TZ prefixes are not allowed")
	}
	if spec == "" {
		return spec, zone, nil, nil
	}
	schedule, err := workflowCronParser.Parse("CRON_TZ=" + zone + " " + spec)
	if err != nil {
		return "", "", nil, fmt.Errorf("invalid schedule: %w", err)
	}
	return spec, zone, schedule, nil
}

func resolvedWorkflowTimeout(value *string, fallback time.Duration) (string, error) {
	if fallback == 0 {
		fallback = defaultWorkflowRunTimeout
	}
	if value != nil {
		duration, err := parseWorkflowTimeout(*value)
		if err != nil {
			return "", err
		}
		return duration.String(), nil
	}
	if fallback <= 0 {
		return "", errors.New("workflow timeout must be positive")
	}
	return fallback.String(), nil
}
func parseWorkflowTimeout(value string) (time.Duration, error) {
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, errors.New("workflow timeout must be a positive Go duration")
	}
	return duration, nil
}
