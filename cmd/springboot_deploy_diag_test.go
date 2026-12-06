package cmd

import (
	"reflect"
	"strings"
	"testing"
)

func TestNotRunningAfterClean(t *testing.T) {
	// After `springboot clean` and a deploy that started only the app.
	all := []string{"nginx", "app", "postgres", "certbot", "backup"}
	got := notRunning(all, []string{"app"}, "app")
	want := []string{"backup", "certbot", "nginx", "postgres"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("notRunning = %v, want %v", got, want)
	}
}

func TestNotRunningWholeStackUp(t *testing.T) {
	all := []string{"app", "postgres", "nginx"}
	if got := notRunning(all, []string{"nginx", "postgres", "app"}, "app"); len(got) != 0 {
		t.Errorf("notRunning = %v, want none", got)
	}
}

// The tail of a crash-looping Paketo image: the failure, a stack trace, then
// the Native Memory Tracking report printed on exit and the next boot.
const crashLoopLogs = `Starting MastApplication
2026-12-06T18:24:11.862Z ERROR 1 --- [mast] [main] o.s.boot.SpringApplication : Application run failed

org.springframework.beans.factory.UnsatisfiedDependencyException: Error creating bean with name 'flywayInitializer': Unable to obtain connection from database: The connection attempt failed.
-------------------------------------------------------------------------
SQL State  : 08001
Message    : The connection attempt failed.

	at org.springframework.beans.factory.support.ConstructorResolver.createArgumentArray(ConstructorResolver.java:804)
	at org.springframework.beans.factory.support.ConstructorResolver.autowireConstructor(ConstructorResolver.java:240)

Native Memory Tracking:
-                 Metaspace (reserved=67298808, committed=43705848)
Calculating JVM memory based on 3179040K available memory
`

func TestStartupFailureFindsCauseUnderNMTReport(t *testing.T) {
	got := strings.Join(startupFailure(crashLoopLogs), "\n")
	for _, want := range []string{"Application run failed", "The connection attempt failed", "SQL State  : 08001"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"ConstructorResolver", "Native Memory Tracking", "Metaspace"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("should stop before %q:\n%s", unwanted, got)
		}
	}
}

func TestStartupFailurePrefersBannerAndLatestAttempt(t *testing.T) {
	logs := `***************************
APPLICATION FAILED TO START
***************************

Description:

Old failure.
Application run failed
***************************
APPLICATION FAILED TO START
***************************

Description:

Failed to configure a DataSource: 'url' attribute is not specified.

Action:

Consider defining a bean.
`
	got := startupFailure(logs)
	if len(got) == 0 || !strings.HasPrefix(got[0], "***") {
		t.Fatalf("want the banner's top row first, got %q", got)
	}
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, "Old failure") || !strings.Contains(joined, "Consider defining a bean.") {
		t.Errorf("want the latest banner only:\n%s", joined)
	}
}

func TestStartupFailureNoneFound(t *testing.T) {
	if got := startupFailure("Started MastApplication in 4.2 seconds\n"); got != nil {
		t.Errorf("want nil, got %q", got)
	}
}
