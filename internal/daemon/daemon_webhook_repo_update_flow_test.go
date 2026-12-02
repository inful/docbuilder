package daemon

import (
	"context"
	"testing"
	"time"

	"git.home.luguber.info/inful/docbuilder/internal/build/queue"
	"git.home.luguber.info/inful/docbuilder/internal/config"
	"git.home.luguber.info/inful/docbuilder/internal/daemon/events"
	"git.home.luguber.info/inful/docbuilder/internal/forge"
	"git.home.luguber.info/inful/docbuilder/internal/git"
	"github.com/stretchr/testify/require"
)

type fixedRemoteHeadChecker struct {
	changed bool
	sha     string
	err     error
}

func (f fixedRemoteHeadChecker) CheckRemoteChanged(_ context.Context, _ *git.RemoteHeadCache, _ config.Repository, _ string) (bool, string, error) {
	return f.changed, f.sha, f.err
}

func TestDaemon_WebhookRepoUpdateFlow_RemoteChanged_EnqueuesBuild(t *testing.T) {
	tcs := []struct {
		name   string
		branch string
	}{
		{name: "short_branch", branch: "main"},
		{name: "ref_heads_branch", branch: "refs/heads/main"},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			bus := events.NewBus()
			defer bus.Close()

			bq := queue.NewBuildQueue(10, 1, noOpBuilder{})
			bq.Start(ctx)
			defer bq.Stop(context.Background())

			cfg := &config.Config{
				Version: "2.0",
				Repositories: []config.Repository{{
					Name:   "org/repo",
					URL:    "https://forgejo.example.com/org/repo.git",
					Branch: "main",
					Paths:  []string{"docs"},
				}},
			}

			d := daemonForTest(t, daemonForTestOpts{
				Config:           cfg,
				OrchestrationBus: bus,
				BuildQueue:       bq,
			})
			d.lifecycle.status.Store(StatusRunning)

			debouncer, err := NewBuildDebouncer(bus, BuildDebouncerConfig{
				QuietWindow: 50 * time.Millisecond,
				MaxDelay:    100 * time.Millisecond,
				CheckBuildRunning: func() bool {
					return len(bq.GetActiveJobs()) > 0
				},
				PollInterval: 5 * time.Millisecond,
			})
			require.NoError(t, err)
			d.build.buildDebouncer = debouncer

			cache, err := git.NewRemoteHeadCache("")
			require.NoError(t, err)
			d.build.repoUpdater = NewRepoUpdater(bus, fixedRemoteHeadChecker{changed: true, sha: "deadbeef"}, cache, d.currentReposForOrchestratedBuild)

			repoUpdatedCh, unsubRepoUpdated := events.Subscribe[events.RepoUpdated](bus, 10)
			defer unsubRepoUpdated()

			go d.runWebhookReceivedConsumer(ctx)
			go d.runBuildNowConsumer(ctx)
			go d.build.repoUpdater.Run(ctx)
			go func() { _ = debouncer.Run(ctx) }()

			select {
			case <-d.build.repoUpdater.Ready():
			case <-time.After(1 * time.Second):
				t.Fatal("timed out waiting for repo updater ready")
			}
			select {
			case <-debouncer.Ready():
			case <-time.After(1 * time.Second):
				t.Fatal("timed out waiting for debouncer ready")
			}

			// Avoid flaky races where the webhook event is published before consumers subscribe.
			require.Eventually(t, func() bool {
				return events.SubscriberCount[events.WebhookReceived](bus) > 0
			}, 1*time.Second, 10*time.Millisecond)
			// The debouncer emits BuildNow after the quiet window. If the
			// build-now consumer has not subscribed by then, the event is
			// dropped and no build is ever enqueued — the job below would
			// never reach a completed state.
			require.Eventually(t, func() bool {
				return events.SubscriberCount[events.BuildNow](bus) > 0
			}, 2*time.Second, 10*time.Millisecond)

			jobID := d.TriggerWebhookBuild("", "org/repo", tc.branch, []string{"docs/README.md"})
			require.NotEmpty(t, jobID)

			select {
			case got := <-repoUpdatedCh:
				require.Equal(t, jobID, got.JobID)
				require.True(t, got.Changed)
				require.Equal(t, "deadbeef", got.CommitSHA)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for RepoUpdated")
			}

			// Generous budget: CI runs this under -race with the whole
			// package suite in parallel.
			require.Eventually(t, func() bool {
				job, ok := bq.JobSnapshot(jobID)
				return ok && job != nil && job.Status == queue.BuildStatusCompleted
			}, 15*time.Second, 10*time.Millisecond)
		})
	}
}

func TestDaemon_WebhookRepoUpdateFlow_RemoteUnchanged_DoesNotEnqueueBuild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	bus := events.NewBus()
	defer bus.Close()

	bq := queue.NewBuildQueue(10, 1, noOpBuilder{})
	bq.Start(ctx)
	defer bq.Stop(context.Background())

	cfg := &config.Config{
		Version: "2.0",
		Repositories: []config.Repository{{
			Name:   "org/repo",
			URL:    "https://forgejo.example.com/org/repo.git",
			Branch: "main",
			Paths:  []string{"docs"},
		}},
	}

	d := daemonForTest(t, daemonForTestOpts{
		Config:           cfg,
		OrchestrationBus: bus,
		BuildQueue:       bq,
	})
	d.lifecycle.status.Store(StatusRunning)

	debouncer, err := NewBuildDebouncer(bus, BuildDebouncerConfig{
		QuietWindow:       50 * time.Millisecond,
		MaxDelay:          100 * time.Millisecond,
		CheckBuildRunning: func() bool { return false },
		PollInterval:      5 * time.Millisecond,
	})
	require.NoError(t, err)
	d.build.buildDebouncer = debouncer

	cache, err := git.NewRemoteHeadCache("")
	require.NoError(t, err)
	d.build.repoUpdater = NewRepoUpdater(bus, fixedRemoteHeadChecker{changed: false, sha: "deadbeef"}, cache, d.currentReposForOrchestratedBuild)

	repoUpdatedCh, unsubRepoUpdated := events.Subscribe[events.RepoUpdated](bus, 10)
	defer unsubRepoUpdated()

	buildRequestedCh, unsubBuildRequested := events.Subscribe[events.BuildRequested](bus, 10)
	defer unsubBuildRequested()

	go d.runWebhookReceivedConsumer(ctx)
	go d.runBuildNowConsumer(ctx)
	go d.build.repoUpdater.Run(ctx)
	go func() { _ = debouncer.Run(ctx) }()

	select {
	case <-d.build.repoUpdater.Ready():
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for repo updater ready")
	}
	select {
	case <-debouncer.Ready():
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for debouncer ready")
	}

	// Avoid flaky races where the webhook event is published before consumers subscribe.
	require.Eventually(t, func() bool {
		return events.SubscriberCount[events.WebhookReceived](bus) > 0
	}, 1*time.Second, 10*time.Millisecond)
	// The build-now consumer must be subscribed too: otherwise a dropped
	// BuildNow would make the "no build enqueued" assertions below pass
	// for the wrong reason.
	require.Eventually(t, func() bool {
		return events.SubscriberCount[events.BuildNow](bus) > 0
	}, 2*time.Second, 10*time.Millisecond)

	jobID := d.TriggerWebhookBuild("", "org/repo", "main", nil)
	require.NotEmpty(t, jobID)

	select {
	case got := <-repoUpdatedCh:
		require.Equal(t, jobID, got.JobID)
		require.False(t, got.Changed)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RepoUpdated")
	}

	select {
	case <-buildRequestedCh:
		t.Fatal("expected no BuildRequested when repo unchanged")
	case <-time.After(150 * time.Millisecond):
		// ok
	}

	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, ok := bq.JobSnapshot(jobID); ok {
			t.Fatalf("expected no job enqueued for %s", jobID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDaemon_WebhookRepoUpdateFlow_DiscoveryMode_RemoteUnchanged_DoesNotEnqueueBuild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	bus := events.NewBus()
	defer bus.Close()

	bq := queue.NewBuildQueue(10, 1, noOpBuilder{})
	bq.Start(ctx)
	defer bq.Stop(context.Background())

	cfg := &config.Config{
		Version: "2.0",
		Daemon:  &config.DaemonConfig{Sync: config.SyncConfig{Schedule: "0 */4 * * *"}},
		Forges: []*config.ForgeConfig{{
			Name:    "forge-1",
			Type:    config.ForgeForgejo,
			BaseURL: "https://forgejo.example.com",
		}},
	}

	forgeManager := forge.NewForgeManager()
	forgeManager.AddForge(cfg.Forges[0], fakeForgeClient{})

	d := daemonForTest(t, daemonForTestOpts{
		Config:           cfg,
		OrchestrationBus: bus,
		BuildQueue:       bq,
		ForgeManager:     forgeManager,
		Discovery:        forge.NewDiscoveryService(forgeManager, cfg.Filtering),
		DiscoveryCache:   NewDiscoveryCache(),
	})
	d.lifecycle.status.Store(StatusRunning)

	d.discover.discoveryCache.Update(&forge.DiscoveryResult{Repositories: []*forge.Repository{{
		Name:          "repo",
		FullName:      "org/repo",
		CloneURL:      "https://forgejo.example.com/org/repo.git",
		SSHURL:        "ssh://git@forgejo.example.com/org/repo.git",
		DefaultBranch: "main",
		Metadata:      map[string]string{"forge_name": "forge-1"},
	}}})

	debouncer, err := NewBuildDebouncer(bus, BuildDebouncerConfig{
		QuietWindow:       50 * time.Millisecond,
		MaxDelay:          100 * time.Millisecond,
		CheckBuildRunning: func() bool { return false },
		PollInterval:      5 * time.Millisecond,
	})
	require.NoError(t, err)
	d.build.buildDebouncer = debouncer

	cache, err := git.NewRemoteHeadCache("")
	require.NoError(t, err)
	d.build.repoUpdater = NewRepoUpdater(bus, fixedRemoteHeadChecker{changed: false, sha: "deadbeef"}, cache, d.currentReposForOrchestratedBuild)

	repoUpdatedCh, unsubRepoUpdated := events.Subscribe[events.RepoUpdated](bus, 10)
	defer unsubRepoUpdated()

	buildRequestedCh, unsubBuildRequested := events.Subscribe[events.BuildRequested](bus, 10)
	defer unsubBuildRequested()

	go d.runWebhookReceivedConsumer(ctx)
	go d.runBuildNowConsumer(ctx)
	go d.build.repoUpdater.Run(ctx)
	go func() { _ = debouncer.Run(ctx) }()

	select {
	case <-d.build.repoUpdater.Ready():
	case <-time.After(250 * time.Millisecond):
		t.Fatal("timed out waiting for repo updater ready")
	}
	select {
	case <-debouncer.Ready():
	case <-time.After(250 * time.Millisecond):
		t.Fatal("timed out waiting for debouncer ready")
	}

	// Avoid flaky races where the webhook event is published before consumers subscribe.
	require.Eventually(t, func() bool {
		return events.SubscriberCount[events.WebhookReceived](bus) > 0
	}, 1*time.Second, 10*time.Millisecond)
	// The build-now consumer must be subscribed too: otherwise a dropped
	// BuildNow would make the "no build enqueued" assertions below pass
	// for the wrong reason.
	require.Eventually(t, func() bool {
		return events.SubscriberCount[events.BuildNow](bus) > 0
	}, 2*time.Second, 10*time.Millisecond)

	jobID := d.TriggerWebhookBuild("forge-1", "org/repo", "main", nil)
	require.NotEmpty(t, jobID)

	select {
	case got := <-repoUpdatedCh:
		require.Equal(t, jobID, got.JobID)
		require.False(t, got.Changed)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RepoUpdated")
	}

	select {
	case <-buildRequestedCh:
		t.Fatal("expected no BuildRequested when repo unchanged")
	case <-time.After(150 * time.Millisecond):
		// ok
	}

	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, ok := bq.JobSnapshot(jobID); ok {
			t.Fatalf("expected no job enqueued for %s", jobID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
