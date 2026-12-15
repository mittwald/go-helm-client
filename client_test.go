package helmclient

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/kube"

	"helm.sh/helm/v4/pkg/action"

	"helm.sh/helm/v4/pkg/repo/v1"
	"k8s.io/client-go/rest"
)

func TestChartRepositoriesUseEachClientsCache(t *testing.T) {
	server := newChartRepositoryServer(t)
	for range 2 {
		dir := t.TempDir()
		config := filepath.Join(dir, "repositories.yaml")
		client := newRepositoryClient(t, dir, config)
		addChartRepository(t, client, "local", server.URL)

		assertChartRepositories(t, config, map[string]string{"local": server.URL})
		if _, err := os.Stat(filepath.Join(dir, "repository", "local-index.yaml")); err != nil {
			t.Fatal(err)
		}
		// A duplicate on the same client is ignored, even if the URL changes.
		addChartRepository(t, client, "local", server.URL+"/missing")
		assertChartRepositories(t, config, map[string]string{"local": server.URL})
	}
}

func TestChartRepositoriesPreserveSharedConfig(t *testing.T) {
	server := newChartRepositoryServer(t)
	config := filepath.Join(t.TempDir(), "repositories.yaml")
	seed := repo.NewFile()
	seed.Add(&repo.Entry{Name: "existing", URL: server.URL})
	if err := seed.WriteFile(config, 0o644); err != nil {
		t.Fatal(err)
	}
	first := newRepositoryClient(t, t.TempDir(), config)
	second := newRepositoryClient(t, t.TempDir(), config)
	addChartRepository(t, first, "first", server.URL)
	addChartRepository(t, second, "second", server.URL)
	want := map[string]string{"existing": server.URL, "first": server.URL, "second": server.URL}
	assertChartRepositories(t, config, want)

	if err := first.UpdateChartRepos(); err != nil {
		t.Fatal(err)
	}
	assertChartRepositories(t, config, want)

	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := first.UpdateChartRepos(); err != nil {
		t.Fatal(err)
	}
	assertChartRepositories(t, config, map[string]string{"first": server.URL})
}

func TestChartRepositoriesRejectConflictingSharedName(t *testing.T) {
	first := newChartRepositoryServer(t)
	second := newChartRepositoryServer(t)
	dir := t.TempDir()
	config := filepath.Join(dir, "repositories.yaml")
	addChartRepository(t, newRepositoryClient(t, dir, config), "local", first.URL)

	client := newRepositoryClient(t, dir, config)
	index := filepath.Join(dir, "repository", "local-index.yaml")
	if err := os.WriteFile(index, []byte("first index"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.AddOrUpdateChartRepo(repo.Entry{Name: "local", URL: second.URL}); err == nil {
		t.Fatal("expected conflicting repository URLs to be rejected")
	}
	assertChartRepositories(t, config, map[string]string{"local": first.URL})
	if got, err := os.ReadFile(index); err != nil || string(got) != "first index" {
		t.Fatalf("shared index changed: %q, err = %v", got, err)
	}
	addChartRepository(t, client, "local", first.URL)
}

func TestChartRepositoriesPreserveMalformedConfig(t *testing.T) {
	server := newChartRepositoryServer(t)
	dir := t.TempDir()
	config := filepath.Join(dir, "repositories.yaml")
	client := newRepositoryClient(t, dir, config)
	entry := repo.Entry{Name: "local", URL: server.URL}

	for _, malformed := range []string{"repositories: [", "repositories: [null]"} {
		if err := os.WriteFile(config, []byte(malformed), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := client.AddOrUpdateChartRepo(entry); err == nil {
			t.Fatalf("expected an error for malformed repository config %q", malformed)
		}
		if got, err := os.ReadFile(config); err != nil || string(got) != malformed {
			t.Fatalf("repository config = %q, err = %v, want %q", got, err, malformed)
		}
	}

	// A failed write must not suppress the next attempt to add the same name.
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	addChartRepository(t, client, entry.Name, entry.URL)
	assertChartRepositories(t, config, map[string]string{entry.Name: entry.URL})
}

func newChartRepositoryServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index.yaml" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("apiVersion: v1\nentries: {}\n"))
	}))
	t.Cleanup(server.Close)
	return server
}

func newRepositoryClient(t *testing.T, dir, config string) Client {
	t.Helper()
	client, err := New(&Options{
		Namespace:        "test",
		RepositoryConfig: config,
		RepositoryCache:  filepath.Join(dir, "repository"),
		RegistryConfig:   filepath.Join(dir, "registry.json"),
		ContentCache:     filepath.Join(dir, "content"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func addChartRepository(t *testing.T, client Client, name, url string) {
	t.Helper()
	if err := client.AddOrUpdateChartRepo(repo.Entry{Name: name, URL: url}); err != nil {
		t.Fatalf("add repository %q: %v", name, err)
	}
}

func assertChartRepositories(t *testing.T, config string, want map[string]string) {
	t.Helper()
	cfg, err := repo.LoadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repositories) != len(want) {
		t.Fatalf("repositories in %s = %v, want %d entries", config, cfg.Repositories, len(want))
	}
	for name, url := range want {
		if entry := cfg.Get(name); entry == nil || entry.URL != url {
			t.Errorf("repository %q = %+v, want URL %q", name, entry, url)
		}
	}
}

func ExampleNew() {
	var outputBuffer bytes.Buffer

	opt := &Options{
		Namespace:        "default", // Change this to the namespace you wish the client to operate in.
		RepositoryCache:  "/tmp/.helmcache",
		RepositoryConfig: "/tmp/.helmrepo",
		ContentCache:     "/tmp/.helmcontent",
		Debug:            true,
		Linting:          true,
		DebugLog:         func(format string, v ...interface{}) {},
		Output:           &outputBuffer, // Not mandatory, leave open for default os.Stdout
	}

	helmClient, err := New(opt)
	if err != nil {
		panic(err)
	}
	_ = helmClient
}

func ExampleNewClientFromRestConf() {
	opt := &RestConfClientOptions{
		Options: &Options{
			Namespace:        "default", // Change this to the namespace you wish the client to operate in.
			RepositoryCache:  "/tmp/.helmcache",
			RepositoryConfig: "/tmp/.helmrepo",
			ContentCache:     "/tmp/.helmcontent",
			Debug:            true,
			Linting:          true, // Change this to false if you don't want linting.
			DebugLog: func(format string, v ...interface{}) {
				// Change this to your own logger. Default is 'log.Printf(format, v...)'.
			},
		},
		RestConfig: &rest.Config{},
	}

	helmClient, err := NewClientFromRestConf(opt)
	if err != nil {
		panic(err)
	}
	_ = helmClient
}

func ExampleNewClientFromKubeConf() {
	opt := &KubeConfClientOptions{
		Options: &Options{
			Namespace:        "default", // Change this to the namespace you wish to install the chart in.
			RepositoryCache:  "/tmp/.helmcache",
			RepositoryConfig: "/tmp/.helmrepo",
			ContentCache:     "/tmp/.helmcontent",
			Debug:            true,
			Linting:          true, // Change this to false if you don't want linting.
			DebugLog: func(format string, v ...interface{}) {
				// Change this to your own logger. Default is 'log.Printf(format, v...)'.
			},
		},
		KubeContext: "",
		KubeConfig:  []byte{},
	}

	helmClient, err := NewClientFromKubeConf(opt, Burst(100), Timeout(10e9))
	if err != nil {
		panic(err)
	}
	_ = helmClient
}

func TestSetEnvSettingsSetsDefaultContentCacheForNilOptions(t *testing.T) {
	testDefaultContentCache(t, nil)
}

func TestSetEnvSettingsSetsDefaultContentCacheForEmptyOptions(t *testing.T) {
	testDefaultContentCache(t, &Options{})
}

func testDefaultContentCache(t *testing.T, options *Options) {
	t.Helper()

	settings := cli.New()
	if err := setEnvSettings(&options, settings); err != nil {
		t.Fatal(err)
	}

	if settings.ContentCache != defaultContentCachePath {
		t.Fatalf("expected default content cache %q, got %q", defaultContentCachePath, settings.ContentCache)
	}
}

func TestSetEnvSettingsAllowsContentCacheOverride(t *testing.T) {
	settings := cli.New()
	options := &Options{
		ContentCache: "/custom/content-cache",
	}

	if err := setEnvSettings(&options, settings); err != nil {
		t.Fatal(err)
	}

	if settings.ContentCache != options.ContentCache {
		t.Fatalf("expected content cache %q, got %q", options.ContentCache, settings.ContentCache)
	}
}

func ExampleHelmClient_AddOrUpdateChartRepo_public() {
	// Define a public chart repository.
	chartRepo := repo.Entry{
		Name: "stable",
		URL:  "https://charts.helm.sh/stable",
	}

	// Add a chart-repository to the client.
	if err := helmClient.AddOrUpdateChartRepo(chartRepo); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_AddOrUpdateChartRepo_private() {
	// Define a private chart repository
	chartRepo := repo.Entry{
		Name:     "stable",
		URL:      "https://private-chartrepo.somedomain.com",
		Username: "foo",
		Password: "bar",
		// Since helm 3.6.1 it is necessary to pass 'PassCredentialsAll = true'.
		PassCredentialsAll: true,
	}

	// Add a chart-repository to the client.
	if err := helmClient.AddOrUpdateChartRepo(chartRepo); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_InstallOrUpgradeChart() {
	// Define the chart to be installed
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "stable/etcd-operator",
		Namespace:    "default",
		UpgradeCRDs:  true,
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
	}

	// Install a chart release.
	// Note that helmclient.Options.Namespace should ideally match the namespace in chartSpec.Namespace.
	if _, err := helmClient.InstallOrUpgradeChart(context.Background(), &chartSpec, nil); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_InstallOrUpgradeChart_useChartDirectory() {
	// Use an unpacked chart directory.
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "/path/to/stable/etcd-operator",
		Namespace:    "default",
		UpgradeCRDs:  true,
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
	}

	if _, err := helmClient.InstallOrUpgradeChart(context.Background(), &chartSpec, nil); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_InstallOrUpgradeChart_useLocalChartArchive() {
	// Use an archived chart directory.
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "/path/to/stable/etcd-operator.tar.gz",
		Namespace:    "default",
		UpgradeCRDs:  true,
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
	}

	if _, err := helmClient.InstallOrUpgradeChart(context.Background(), &chartSpec, nil); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_InstallOrUpgradeChart_useURL() {
	// Use an archived chart directory via URL.
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "http://helm.whatever.com/repo/etcd-operator.tar.gz",
		Namespace:    "default",
		UpgradeCRDs:  true,
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
	}

	if _, err := helmClient.InstallOrUpgradeChart(context.Background(), &chartSpec, nil); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_InstallOrUpgradeChart_useDefaultRollBackStrategy() {
	// Define the chart to be installed
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "stable/etcd-operator",
		Namespace:    "default",
		UpgradeCRDs:  true,
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
	}

	// Use the default rollback strategy offer by HelmClient (revert to the previous version).
	opts := GenericHelmOptions{
		RollBack: helmClient,
	}

	// Install a chart release.
	// Note that helmclient.Options.Namespace should ideally match the namespace in chartSpec.Namespace.
	if _, err := helmClient.InstallOrUpgradeChart(context.Background(), &chartSpec, &opts); err != nil {
		panic(err)
	}
}

type customRollBack struct {
	HelmClient
}

var _ RollBack = &customRollBack{}

func (c customRollBack) RollbackRelease(spec *ChartSpec) error {
	client := action.NewRollback(c.ActionConfig)

	client.ForceReplace = true

	return client.Run(spec.ReleaseName)
}

func ExampleHelmClient_InstallOrUpgradeChart_useCustomRollBackStrategy() {
	// Define the chart to be installed
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "stable/etcd-operator",
		Namespace:    "default",
		UpgradeCRDs:  true,
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
	}

	// Use a custom rollback strategy (customRollBack needs to implement RollBack).
	rollBacker := customRollBack{}

	opts := GenericHelmOptions{
		RollBack: rollBacker,
	}

	// Install a chart release.
	// Note that helmclient.Options.Namespace should ideally match the namespace in chartSpec.Namespace.
	if _, err := helmClient.InstallOrUpgradeChart(context.Background(), &chartSpec, &opts); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_LintChart() {
	// Define a chart with custom values to be tested.
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "stable/etcd-operator",
		Namespace:    "default",
		UpgradeCRDs:  true,
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
		ValuesYaml: `deployments:
  etcdOperator: true
  backupOperator: false`,
	}

	if err := helmClient.LintChart(&chartSpec); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_TemplateChart() {
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "stable/etcd-operator",
		Namespace:    "default",
		UpgradeCRDs:  true,
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
		ValuesYaml: `deployments:
  etcdOperator: true
  backupOperator: false`,
	}

	options := &HelmTemplateOptions{
		KubeVersion: &common.KubeVersion{
			Version: "v1.23.10",
			Major:   "1",
			Minor:   "23",
		},
		APIVersions: []string{
			"helm.sh/v1/Test",
		},
	}

	_, err := helmClient.TemplateChart(&chartSpec, options)
	if err != nil {
		panic(err)
	}
}

func ExampleHelmClient_UpdateChartRepos() {
	// Update the list of chart repositories.
	if err := helmClient.UpdateChartRepos(); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_UninstallRelease() {
	// Define the released chart to be installed.
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "stable/etcd-operator",
		Namespace:    "default",
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
		DryRun:       true,
		KeepHistory:  true,
	}

	// Uninstall the chart release.
	// Note that helmclient.Options.Namespace should ideally match the namespace in chartSpec.Namespace.
	if err := helmClient.UninstallRelease(&chartSpec); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_UninstallReleaseByName() {
	// Uninstall a release by name.
	if err := helmClient.UninstallReleaseByName("etcd-operator"); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_ListDeployedReleases() {
	// List all deployed releases.
	if _, err := helmClient.ListDeployedReleases(); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_GetReleaseValues() {
	// Get the values of a deployed release.
	if _, err := helmClient.GetReleaseValues("etcd-operator", true); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_GetRelease() {
	// Get specific details of a deployed release.
	if _, err := helmClient.GetRelease("etcd-operator"); err != nil {
		panic(err)
	}
}

func ExampleHelmClient_RollbackRelease() {
	// Define the released chart to be installed
	chartSpec := ChartSpec{
		ReleaseName:  "etcd-operator",
		ChartName:    "stable/etcd-operator",
		Namespace:    "default",
		UpgradeCRDs:  true,
		WaitStrategy: kube.StatusWatcherStrategy,
		Timeout:      32 * time.Second,
	}

	// Rollback to the previous version of the release.
	if err := helmClient.RollbackRelease(&chartSpec); err != nil {
		return
	}
}
