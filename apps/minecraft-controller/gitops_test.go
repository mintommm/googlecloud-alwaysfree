package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestVerifyRuleApplicationOutput(t *testing.T) {
	expected := map[string]string{
		"difficulty":      "peaceful",
		"dofiretick":      "false",
		"keepinventory":   "true",
		"pvp":             "false",
		"showcoordinates": "true",
	}

	t.Run("Success_OfficialBedrockFormat", func(t *testing.T) {
		output := strings.Join([]string{
			"[2027-01-01 00:00:01:123 INFO] Set game difficulty to Peaceful",
			"[2027-01-01 00:00:01:423 INFO] Game rule doFireTick has been updated to false",
			"[2027-01-01 00:00:01:723 INFO] Game rule keepInventory has been updated to true",
			"[2027-01-01 00:00:02:023 INFO] Game rule pvp has been updated to false",
			"[2027-01-01 00:00:02:323 INFO] Game rule showCoordinates has been updated to true",
		}, "\n")
		if err := verifyRuleApplicationOutput(expected, output); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("Success_NumericDifficultyAndTheVariant", func(t *testing.T) {
		output := strings.Join([]string{
			"Set the game difficulty to 0",
			"Game rule dofiretick has been updated to false",
			"Game rule keepinventory has been updated to true",
			"Game rule pvp has been updated to false",
			"Game rule showcoordinates has been updated to true",
		}, "\n")
		if err := verifyRuleApplicationOutput(expected, output); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("Success_RepeatedRuleUsesLastValue", func(t *testing.T) {
		output := strings.Join([]string{
			"Set game difficulty to Easy",
			"Set game difficulty to Peaceful",
			"Game rule dofiretick has been updated to true",
			"Game rule dofiretick has been updated to false",
			"Game rule keepinventory has been updated to true",
			"Game rule pvp has been updated to false",
			"Game rule showcoordinates has been updated to true",
		}, "\n")
		if err := verifyRuleApplicationOutput(expected, output); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("Error_MissingRule", func(t *testing.T) {
		output := strings.Join([]string{
			"Set game difficulty to Peaceful",
			"Game rule dofiretick has been updated to false",
			"Game rule pvp has been updated to false",
			"Game rule showcoordinates has been updated to true",
		}, "\n")
		err := verifyRuleApplicationOutput(expected, output)
		if err == nil {
			t.Fatal("expected error for missing keepinventory rule, got nil")
		}
		if !strings.Contains(err.Error(), "keepinventory") {
			t.Errorf("error %q should mention keepinventory", err.Error())
		}
	})

	t.Run("Error_MismatchedValue", func(t *testing.T) {
		output := strings.Join([]string{
			"Set game difficulty to Easy",
			"Game rule dofiretick has been updated to false",
			"Game rule keepinventory has been updated to true",
			"Game rule pvp has been updated to false",
			"Game rule showcoordinates has been updated to true",
		}, "\n")
		err := verifyRuleApplicationOutput(expected, output)
		if err == nil {
			t.Fatal("expected error for mismatched difficulty, got nil")
		}
		if !strings.Contains(err.Error(), "difficulty") {
			t.Errorf("error %q should mention difficulty", err.Error())
		}
	})
}

func TestApplyWorldRulesWithRetry(t *testing.T) {
	world := &ResolvedWorldConfig{
		ID:       "kiseki",
		Commands: []string{"difficulty peaceful", "gamerule keepinventory true"},
		Rules: map[string]string{
			"difficulty":    "peaceful",
			"keepinventory": "true",
		},
	}

	goodOutput := "Set game difficulty to Peaceful\nGame rule keepinventory has been updated to true\n"
	badOutput := "Set game difficulty to Easy\n"

	t.Run("SucceedsOnFirstAttempt", func(t *testing.T) {
		calls := 0
		retries := 0
		err := applyWorldRulesWithRetry(context.Background(), world, 3, []time.Duration{0, 0}, func(script string) (string, error) {
			calls++
			if !strings.Contains(script, "START_LINE=") {
				t.Errorf("script should capture START_LINE for verification: %s", script)
			}
			return goodOutput, nil
		}, func(attempt, maxAttempts int, err error) {
			retries++
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 1 || retries != 0 {
			t.Errorf("calls=%d retries=%d, want 1 and 0", calls, retries)
		}
	})

	t.Run("SucceedsOnSecondAttemptAfterMismatch", func(t *testing.T) {
		calls := 0
		var retryAttempts []int
		err := applyWorldRulesWithRetry(context.Background(), world, 3, []time.Duration{0, 0}, func(string) (string, error) {
			calls++
			if calls == 1 {
				return badOutput, nil
			}
			return goodOutput, nil
		}, func(attempt, maxAttempts int, err error) {
			retryAttempts = append(retryAttempts, attempt)
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 2 || len(retryAttempts) != 1 || retryAttempts[0] != 2 {
			t.Errorf("calls=%d retryAttempts=%v, want 2 and [2]", calls, retryAttempts)
		}
	})

	t.Run("FailsAfterThreeAttempts", func(t *testing.T) {
		calls := 0
		retries := 0
		err := applyWorldRulesWithRetry(context.Background(), world, 3, []time.Duration{0, 0}, func(string) (string, error) {
			calls++
			return "", errors.New("ssh timeout")
		}, func(attempt, maxAttempts int, err error) {
			retries++
		})
		if err == nil {
			t.Fatal("expected error after 3 failed attempts, got nil")
		}
		if calls != 3 || retries != 2 {
			t.Errorf("calls=%d retries=%d, want 3 and 2", calls, retries)
		}
	})
}

func TestStartupSequenceOrderAndFailClosed(t *testing.T) {
	t.Run("Success_RulesVerifiedBeforeDNSUpdate", func(t *testing.T) {
		var events []string
		world, ip, propagated, err := runStartupSequence(context.Background(), startupSteps{
			startInstance: func(context.Context) error {
				events = append(events, "start")
				return nil
			},
			getIP: func() (string, error) {
				events = append(events, "get_ip")
				return "34.84.126.40", nil
			},
			applyRules: func() (*ResolvedWorldConfig, error) {
				events = append(events, "apply_rules")
				return &ResolvedWorldConfig{ID: "kiseki"}, nil
			},
			updateDNS: func(targetIP string) error {
				events = append(events, "update_dns:"+targetIP)
				return nil
			},
			waitDNS: func(targetIP string) bool {
				events = append(events, "wait_dns:"+targetIP)
				return true
			},
			failClosedShutdown: func() {
				events = append(events, "fail_closed_shutdown")
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if world.ID != "kiseki" || ip != "34.84.126.40" || !propagated {
			t.Errorf("unexpected result: world=%+v ip=%q propagated=%v", world, ip, propagated)
		}
		want := "start,get_ip,apply_rules,update_dns:34.84.126.40,wait_dns:34.84.126.40"
		if got := strings.Join(events, ","); got != want {
			t.Errorf("events = %q, want %q", got, want)
		}
	})

	t.Run("Failure_SkipsDNSAndTriggersFailClosedShutdown", func(t *testing.T) {
		var events []string
		_, _, propagated, err := runStartupSequence(context.Background(), startupSteps{
			startInstance: func(context.Context) error {
				events = append(events, "start")
				return nil
			},
			getIP: func() (string, error) {
				events = append(events, "get_ip")
				return "34.84.126.40", nil
			},
			applyRules: func() (*ResolvedWorldConfig, error) {
				events = append(events, "apply_rules_failed")
				return &ResolvedWorldConfig{ID: "kiseki"}, errors.New("rule mismatch")
			},
			updateDNS: func(string) error {
				events = append(events, "update_dns")
				return nil
			},
			waitDNS: func(string) bool {
				events = append(events, "wait_dns")
				return true
			},
			failClosedShutdown: func() {
				events = append(events, "fail_closed_shutdown")
			},
		})
		if err == nil {
			t.Fatal("expected error when applyRules fails, got nil")
		}
		if propagated {
			t.Error("expected propagated=false on failure")
		}
		want := "start,get_ip,apply_rules_failed,fail_closed_shutdown"
		if got := strings.Join(events, ","); got != want {
			t.Errorf("events = %q, want %q", got, want)
		}
	})
}

func TestTruncateForLog(t *testing.T) {
	if got := truncateForLog("  hello world  ", 20); got != "hello world" {
		t.Errorf("got %q, want %q", got, "hello world")
	}
	if got := truncateForLog("あいうえお", 5); got != "あいうえお" {
		t.Errorf("exact rune length should not truncate: got %q", got)
	}
	if got := truncateForLog("あいうえおかき", 4); got != "あいうえ...(truncated)" {
		t.Errorf("got %q, want %q", got, "あいうえ...(truncated)")
	}
	if got := truncateForLog("hello", 0); got != "" {
		t.Errorf("maxLen=0 should return empty string, got %q", got)
	}
}

func TestShouldSwitchWorld(t *testing.T) {
	tests := []struct {
		name      string
		current   string
		target    string
		lookupErr error
		want      bool
		wantErr   bool
	}{
		{name: "SameWorld", current: "kiseki", target: "kiseki", want: false},
		{name: "DifferentWorld", current: "lobby", target: "kiseki", want: true},
		{name: "EmptyServerProperties", current: "", target: "kiseki", want: true},
		{name: "LookupErrorPropagates", current: "", target: "kiseki", lookupErr: errors.New("ssh refused"), want: false, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := shouldSwitchWorld(tt.current, tt.target, tt.lookupErr)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
