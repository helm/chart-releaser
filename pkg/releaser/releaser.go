// Copyright The Helm Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package releaser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/Songmu/retry"

	"text/template"

	"helm.sh/helm/v3/pkg/chart"

	"helm.sh/helm/v3/pkg/chart/loader"

	"github.com/helm/chart-releaser/pkg/config"

	"helm.sh/helm/v3/pkg/provenance"
	"helm.sh/helm/v3/pkg/repo"

	"github.com/helm/chart-releaser/pkg/github"
)

// GitHub contains the functions necessary for interacting with GitHub release
// objects
type GitHub interface {
	CreateSignedCommit(ctx context.Context, branch, expectedHead, path, message string, contents []byte) error
	CreateRelease(ctx context.Context, input *github.Release) error
	GetRelease(ctx context.Context, tag string) (*github.Release, error)
	ListReleases(ctx context.Context) ([]*github.Release, error)
	DownloadReleaseAsset(ctx context.Context, asset *github.Asset, path string) error
	ReplaceReleaseAssets(ctx context.Context, input *github.Release) (bool, error)
	CreatePullRequest(owner string, repo string, message string, head string, base string) (string, error)
	GenerateReleaseNotes(ctx context.Context, tag string, previousTag string, commit string) (string, error)
	ListTagsWithPrefix(ctx context.Context, prefix string) ([]string, error)
}

type Git interface {
	Head(workingDir string) (string, error)
	AddWorktree(workingDir string, commitIsh string) (string, error)
	RemoveWorktree(workingDir string, path string) error
	Add(workingDir string, args ...string) error
	Commit(workingDir string, message string) error
	Push(workingDir string, args ...string) error
	Pull(workingDir string, args ...string) error
	GetPushURL(remote string, token string) (string, error)
}

var letters = []rune("abcdefghijklmnopqrstuvwxyz0123456789")

const chartAssetFileExtension = ".tgz"

func init() {
	rand.New(rand.NewSource(time.Now().UnixNano())) // nolint: gosec
}

type Releaser struct {
	config *config.Options
	github GitHub
	git    Git
}

func NewReleaser(config *config.Options, github GitHub, git Git) *Releaser {
	return &Releaser{
		config: config,
		github: github,
		git:    git,
	}
}

// UpdateIndexFile updates the index.yaml file for a given Git repo
func (r *Releaser) UpdateIndexFile() (bool, error) {
	if r.config.SignCommits && (!r.config.Push || r.config.PR) {
		return false, errors.New("--sign-commits requires --push and cannot be used with --pr")
	}
	if r.config.SignCommits && r.config.Token == "" {
		return false, errors.New("--token is required with --sign-commits")
	}
	// if index-path doesn't end with index.yaml we can try and fix it
	if filepath.Base(r.config.IndexPath) != "index.yaml" {
		// if path is a directory then add index.yaml
		if stat, err := os.Stat(r.config.IndexPath); err == nil && stat.IsDir() {
			r.config.IndexPath = filepath.Join(r.config.IndexPath, "index.yaml")
			// otherwise error out
		} else {
			return false, fmt.Errorf("index-path (%s) should be a directory or a file called index.yaml", r.config.IndexPath)
		}
	}

	fmt.Printf("Loading index file from git repository %s\n", r.config.IndexPath)
	worktree, err := r.git.AddWorktree("", r.config.Remote+"/"+r.config.PagesBranch)
	if err != nil {
		return false, err
	}
	defer r.git.RemoveWorktree("", worktree) // nolint: errcheck

	var expectedHead string
	if r.config.SignCommits {
		// Package uploads push through an authenticated URL and may leave the
		// tracking ref behind. Refresh before reading the index and its HEAD.
		if err := r.git.Pull(worktree, "--ff-only", r.config.Remote, r.config.PagesBranch); err != nil {
			return false, fmt.Errorf("refreshing index worktree for GitHub signing: %w", err)
		}
		// Use the exact revision read below, rather than fetching a newer head
		// after merging, which could overwrite concurrent index updates.
		expectedHead, err = r.git.Head(worktree)
		if err != nil {
			return false, err
		}
	}

	// if pages-index-path doesn't end with index.yaml we can try and fix it
	if filepath.Base(r.config.PagesIndexPath) != "index.yaml" {
		// if path is a directory then add index.yaml
		if stat, err := os.Stat(filepath.Join(worktree, r.config.PagesIndexPath)); err == nil && stat.IsDir() {
			r.config.PagesIndexPath = filepath.Join(r.config.PagesIndexPath, "index.yaml")
			// otherwise error out
		} else {
			return false, fmt.Errorf("pages-index-path (%s) should be a directory or a file called index.yaml", r.config.PagesIndexPath)
		}
	}
	indexYamlPath := filepath.Join(worktree, r.config.PagesIndexPath)

	var indexFile *repo.IndexFile
	_, err = os.Stat(indexYamlPath)
	if err == nil { // nolint: gocritic
		indexFile, err = repo.LoadIndexFile(indexYamlPath)
		if err != nil {
			return false, err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		indexFile = repo.NewIndexFile()
	} else {
		return false, err
	}

	var update bool
	if r.config.Rebuild {
		rebuilt, err := r.rebuildIndexFile()
		if err != nil {
			return false, err
		}
		update = !sameEntries(indexFile, rebuilt)
		indexFile = rebuilt
	} else if update, err = r.addPackagesToIndexFile(indexFile); err != nil {
		return false, err
	}

	if !update {
		fmt.Printf("Index %s did not change\n", r.config.IndexPath)
		return false, nil
	}

	fmt.Printf("Updating index %s\n", r.config.IndexPath)
	indexFile.SortEntries()

	indexFile.Generated = time.Now()

	if err := os.MkdirAll(filepath.Dir(r.config.IndexPath), 0o755); err != nil {
		return false, err
	}

	if err := indexFile.WriteFile(r.config.IndexPath, 0644); err != nil {
		return false, err
	}

	if !r.config.Push && !r.config.PR {
		return true, nil
	}

	message, err := renderCommitMessage(r.config.IndexCommitMessage, defaultIndexCommitMessage,
		struct{ PagesIndexPath string }{r.config.PagesIndexPath})
	if err != nil {
		return false, err
	}
	if r.config.SignCommits {
		contents, err := os.ReadFile(r.config.IndexPath)
		if err != nil {
			return false, err
		}
		if err := r.github.CreateSignedCommit(context.TODO(), r.config.PagesBranch, expectedHead,
			filepath.ToSlash(filepath.Clean(r.config.PagesIndexPath)), message, contents); err != nil {
			return false, fmt.Errorf("creating GitHub-signed index commit (if the branch changed, refresh it and rerun): %w", err)
		}
		return true, nil
	}

	if err := os.MkdirAll(filepath.Dir(indexYamlPath), 0o755); err != nil {
		return false, err
	}

	if err := copyFile(r.config.IndexPath, indexYamlPath); err != nil {
		return false, err
	}

	if err := r.git.Pull(worktree, r.config.Remote, r.config.PagesBranch); err != nil {
		return false, err
	}

	if err := r.git.Add(worktree, indexYamlPath); err != nil {
		return false, err
	}

	if err := r.git.Commit(worktree, message); err != nil {
		return false, err
	}

	if err := r.pushToPagesBranch(worktree); err != nil {
		return false, err
	}

	return true, nil
}

// addPackagesToIndexFile adds the chart packages in the package path to the index, using their GitHub releases.
func (r *Releaser) addPackagesToIndexFile(indexFile *repo.IndexFile) (bool, error) {
	// We have to explicitly glob for *.tgz files only. If GPG signing is enabled,
	// this would also return *.tgz.prov files otherwise, which we don't want here.
	chartPackages, err := filepath.Glob(r.config.PackagePath + "/*.tgz")
	if err != nil {
		return false, err
	}

	var update bool
	for _, chartPackage := range chartPackages {
		ch, err := loader.LoadFile(chartPackage)
		if err != nil {
			return false, err
		}
		releaseName, err := r.computeReleaseName(ch)
		if err != nil {
			return false, err
		}

		var release *github.Release
		if err := retry.Retry(3, 3*time.Second, func() error {
			rel, err := r.github.GetRelease(context.TODO(), releaseName)
			if err != nil {
				return err
			}
			release = rel
			return nil
		}); err != nil {
			return false, err
		}

		for _, asset := range release.Assets {
			downloadURL, _ := url.Parse(asset.URL)
			name := filepath.Base(downloadURL.Path)
			// Ignore any other files added in the release by the users.
			if filepath.Ext(name) != chartAssetFileExtension {
				continue
			}
			fmt.Printf("Found %s\n", name)
			updated, err := r.maybeAddToIndexFile(indexFile, downloadURL.String(), asset.APIURL, r.config.PackagePath, release.PublishedAt)
			if err != nil {
				return false, err
			}

			if updated {
				update = true
				break
			}
		}
	}
	return update, nil
}

// rebuildIndexFile builds a new index from the chart packages of all GitHub releases of the repository.
// Each chart version is created at the time its release was published, so rebuilding is idempotent.
func (r *Releaser) rebuildIndexFile() (*repo.IndexFile, error) {
	releases, err := r.github.ListReleases(context.TODO())
	if err != nil {
		return nil, err
	}
	// Add the oldest releases first, like publishing them one by one would.
	slices.SortStableFunc(releases, func(a, b *github.Release) int {
		return a.PublishedAt.Compare(b.PublishedAt)
	})

	dir, err := os.MkdirTemp("", "chart-releaser-rebuild-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	indexFile := repo.NewIndexFile()
	for _, release := range releases {
		for _, asset := range release.Assets {
			downloadURL, err := url.Parse(asset.URL)
			if err != nil {
				return nil, err
			}
			name, err := url.PathUnescape(filepath.Base(downloadURL.Path))
			if err != nil {
				return nil, fmt.Errorf("error decoding filename from URL %s: %w", asset.URL, err)
			}
			// Ignore any other files added in the release by the users.
			if filepath.Ext(name) != chartAssetFileExtension {
				continue
			}
			fmt.Printf("Downloading %s from release %s\n", name, release.Name)
			arch := filepath.Join(dir, name)
			if err := r.github.DownloadReleaseAsset(context.TODO(), asset, arch); err != nil {
				return nil, err
			}
			if _, err := loader.LoadFile(arch); err != nil {
				fmt.Printf("Skipping %s from release %s, it is not a helm chart package: %v\n", name, release.Name, err)
				continue
			}
			if _, err := r.maybeAddToIndexFile(indexFile, downloadURL.String(), asset.APIURL, dir, release.PublishedAt); err != nil {
				return nil, err
			}
		}
	}
	indexFile.SortEntries()
	return indexFile, nil
}

// sameEntries reports whether two indexes have the same chart versions, digests, URLs and creation times.
func sameEntries(a, b *repo.IndexFile) bool {
	if len(a.Entries) != len(b.Entries) {
		return false
	}
	a.SortEntries()
	for name, versions := range b.Entries {
		existing, ok := a.Entries[name]
		if !ok || len(existing) != len(versions) {
			return false
		}
		for i, v := range versions {
			e := existing[i]
			if e.Version != v.Version || e.Digest != v.Digest || !slices.Equal(e.URLs, v.URLs) || !e.Created.Equal(v.Created) {
				return false
			}
		}
	}
	return true
}

const (
	defaultIndexCommitMessage   = "Update {{ .PagesIndexPath }}"
	defaultPackageCommitMessage = "Publishing chart package for {{ .ReleaseName }}"
)

// renderCommitMessage renders the commit message template, falling back to
// the default template when none is configured.
func renderCommitMessage(tmplText, defaultTmplText string, data any) (string, error) {
	if tmplText == "" {
		tmplText = defaultTmplText
	}

	tmpl, err := template.New("commit-message").Parse(tmplText)
	if err != nil {
		return "", fmt.Errorf("invalid commit message template: %w", err)
	}

	var buffer bytes.Buffer
	if err := tmpl.Execute(&buffer, data); err != nil {
		return "", fmt.Errorf("unable to render commit message template: %w", err)
	}

	return buffer.String(), nil
}

func (r *Releaser) computeReleaseName(chart *chart.Chart) (string, error) {
	tmpl, err := template.New("gotpl").Parse(r.config.ReleaseNameTemplate)
	if err != nil {
		return "", err
	}

	var buffer bytes.Buffer
	if err := tmpl.Execute(&buffer, chart.Metadata); err != nil {
		return "", err
	}

	releaseName := buffer.String()
	return releaseName, nil
}

// versionPlaceholder is rendered into the release name template in place of the
// chart version so the surrounding literal parts of the release name can be
// determined. The NUL bytes cannot occur in chart names or template output.
const versionPlaceholder = "\x00version\x00"

// computePreviousReleaseName returns the name of the newest existing release of
// the same chart with a version lower than the version currently being
// released, or an empty string if no such release can be determined (e.g. on
// the first release of a chart or when the release name template does not
// contain the chart version).
func (r *Releaser) computePreviousReleaseName(ctx context.Context, chart *chart.Chart) (string, error) {
	tmpl, err := template.New("gotpl").Parse(r.config.ReleaseNameTemplate)
	if err != nil {
		return "", err
	}

	metadata := *chart.Metadata
	metadata.Version = versionPlaceholder

	var buffer bytes.Buffer
	if err := tmpl.Execute(&buffer, &metadata); err != nil {
		return "", err
	}

	prefix, suffix, found := strings.Cut(buffer.String(), versionPlaceholder)
	if !found {
		return "", nil
	}

	currentVersion, err := semver.NewVersion(chart.Metadata.Version)
	if err != nil {
		return "", nil
	}

	tags, err := r.github.ListTagsWithPrefix(ctx, prefix)
	if err != nil {
		return "", err
	}

	var previousVersion *semver.Version
	previousReleaseName := ""
	for _, tag := range tags {
		if !strings.HasPrefix(tag, prefix) || !strings.HasSuffix(tag, suffix) || len(tag) < len(prefix)+len(suffix) {
			continue
		}
		version, err := semver.NewVersion(tag[len(prefix) : len(tag)-len(suffix)])
		if err != nil {
			// Not a version of this chart, e.g. the tag of another chart
			// whose name shares this chart's name as a prefix.
			continue
		}
		if !version.LessThan(currentVersion) {
			continue
		}
		if previousVersion == nil || version.GreaterThan(previousVersion) {
			previousVersion = version
			previousReleaseName = tag
		}
	}
	return previousReleaseName, nil
}

func (r *Releaser) getReleaseNotes(chart *chart.Chart) string {
	if r.config.ReleaseNotesFile != "" {
		for _, f := range chart.Files {
			if f.Name == r.config.ReleaseNotesFile {
				return string(f.Data)
			}
		}
		fmt.Printf("The release note file %q, is not present in the chart package\n", r.config.ReleaseNotesFile)
	}
	return chart.Metadata.Description
}

// maybeAddToIndexFile adds the chart package at urlStr, read from packagePath, to the index. A non-zero created
// is used as the creation time of the chart version instead of the current time.
func (r *Releaser) maybeAddToIndexFile(indexFile *repo.IndexFile, urlStr, apiURL, packagePath string, created time.Time) (bool, error) {
	// Decode URL-encoded characters in the filename (e.g., %2B -> +)
	filename := filepath.Base(urlStr)
	decodedFilename, err := url.PathUnescape(filename)
	if err != nil {
		return false, fmt.Errorf("error decoding filename from URL %s: %w", urlStr, err)
	}
	arch := filepath.Join(packagePath, decodedFilename)

	// extract chart metadata
	fmt.Printf("Extracting chart metadata from %s\n", arch)
	c, err := loader.LoadFile(arch)
	if err != nil {
		return false, fmt.Errorf("%s is not a helm chart package: %w", arch, err)
	}

	// Get also accepts SemVer constraints, which ignore build metadata.
	// Only skip the exact version so distinct builds retain separate entries.
	for _, entry := range indexFile.Entries[c.Name()] {
		if entry.Version == c.Metadata.Version && !r.config.ReplaceExisting {
			fmt.Printf("Version %s of %s already present in index file\n", c.Metadata.Version, c.Name())
			return false, nil
		}
	}

	// calculate hash
	fmt.Printf("Calculating Hash for %s\n", arch)
	hash, err := provenance.DigestFile(arch)
	if err != nil {
		return false, err
	}

	// remove url name from url as helm's index library
	// adds it in during .Add
	// there should be a better way to handle this :(
	s := strings.Split(urlStr, "/")
	s = s[:len(s)-1]

	if r.config.PackagesWithIndex {
		// the chart will be stored in the same repo as
		// the index file so let's make the path relative
		s = s[:0]
	}

	if r.config.UseAPIAssetURL && !r.config.PackagesWithIndex && apiURL == "" {
		return false, fmt.Errorf("no GitHub API asset URL for %s", decodedFilename)
	}

	replacement := repo.NewIndexFile()
	if err := replacement.MustAdd(c.Metadata, filepath.Base(arch), strings.Join(s, "/"), hash); err != nil {
		return false, err
	}
	candidate := replacement.Entries[c.Name()][0]
	if !created.IsZero() {
		candidate.Created = created
	}
	if r.config.UseAPIAssetURL && !r.config.PackagesWithIndex {
		candidate.URLs = []string{apiURL}
	}
	// Add to index
	if r.config.ReplaceExisting {
		entries := indexFile.Entries[c.Name()]
		kept := make(repo.ChartVersions, 0, len(entries))
		var existing *repo.ChartVersion
		matches := 0
		for _, entry := range entries {
			if entry.Version != c.Metadata.Version {
				kept = append(kept, entry)
			} else {
				existing = entry
				matches++
			}
		}
		// When the creation time comes from a release, a newer release of the same package replaces the entry,
		// so that the newest release wins.
		if matches == 1 && existing.Digest == candidate.Digest && slices.Equal(existing.URLs, candidate.URLs) &&
			(created.IsZero() || existing.Created.Equal(candidate.Created)) {
			return false, nil
		}
		indexFile.Entries[c.Name()] = append(kept, candidate)
		return true, nil
	}
	indexFile.Entries[c.Name()] = append(indexFile.Entries[c.Name()], candidate)
	return true, nil
}

// CreateReleases finds and uploads Helm chart packages to GitHub
func (r *Releaser) CreateReleases() error {
	if r.config.SkipExisting && r.config.ReplaceExisting {
		return errors.New("specify either --skip-existing or --replace-existing, but not both")
	}
	worktree := ""
	if r.config.PackagesWithIndex {
		var err error
		worktree, err = r.git.AddWorktree("", r.config.Remote+"/"+r.config.PagesBranch)
		if err != nil {
			return err
		}

		defer r.git.RemoveWorktree("", worktree) // nolint: errcheck
		remoteURL, err := r.git.GetPushURL(r.config.Remote, r.config.Token)
		if err != nil {
			return err
		}
		if err := r.git.Pull(worktree, "--ff-only", remoteURL, r.config.PagesBranch); err != nil {
			return fmt.Errorf("refreshing Pages worktree: %w", err)
		}
	}

	packages, err := r.getListOfPackages(r.config.PackagePath)
	if err != nil {
		return err
	}

	if len(packages) == 0 {
		return fmt.Errorf("no charts found at %s", r.config.PackagePath)
	}

	committed := false
	for _, p := range packages {
		ch, err := loader.LoadFile(p)
		if err != nil {
			return err
		}
		releaseName, err := r.computeReleaseName(ch)
		if err != nil {
			return err
		}

		release := &github.Release{
			Name:        releaseName,
			Description: r.getReleaseNotes(ch),
			Assets: []*github.Asset{
				{Path: p},
			},
			Commit:               r.config.Commit,
			GenerateReleaseNotes: r.config.GenerateReleaseNotes,
			MakeLatest:           strconv.FormatBool(r.config.MakeReleaseLatest),
			PreRelease:           r.config.PreRelease,
		}
		provFile := fmt.Sprintf("%s.prov", p)
		if _, err := os.Stat(provFile); err == nil {
			asset := &github.Asset{Path: provFile}
			release.Assets = append(release.Assets, asset)
		}
		if r.config.SkipExisting {
			existingRelease, _ := r.github.GetRelease(context.TODO(), releaseName)
			if existingRelease != nil {
				if r.config.PackagesWithIndex {
					pkgTargetPath := filepath.Join(worktree, filepath.Base(p))
					if _, err := os.Stat(pkgTargetPath); errors.Is(err, os.ErrNotExist) {
						changed, err := r.commitPackage(worktree, p, releaseName)
						if err != nil {
							return err
						}
						committed = committed || changed
					} else if err != nil {
						return err
					}
				}
				continue
			}
		}
		if r.config.ReplaceExisting {
			exists, err := r.github.ReplaceReleaseAssets(context.TODO(), release)
			if err != nil {
				return fmt.Errorf("error replacing assets for release %s: %w", releaseName, err)
			}
			if exists {
				if r.config.PackagesWithIndex {
					changed, err := r.commitPackage(worktree, p, releaseName)
					if err != nil {
						return err
					}
					committed = committed || changed
				}
				continue
			}
		}
		if r.config.GenerateReleaseNotes {
			// GitHub's built-in release notes generation compares against the
			// chronologically previous tag of the whole repository, which in
			// repositories with multiple charts is usually a tag of another
			// chart. Generate the notes explicitly against the previous
			// release of the same chart instead, falling back to the built-in
			// behavior when no previous release exists.
			previousReleaseName, err := r.computePreviousReleaseName(context.TODO(), ch)
			if err != nil {
				fmt.Printf("Could not determine the previous release of %s, using GitHub's default release notes: %v\n", releaseName, err)
			} else if previousReleaseName != "" {
				notes, err := r.github.GenerateReleaseNotes(context.TODO(), releaseName, previousReleaseName, r.config.Commit)
				if err != nil {
					fmt.Printf("Could not generate release notes for %s, using GitHub's default release notes: %v\n", releaseName, err)
				} else {
					if release.Description != "" {
						release.Description += "\n\n"
					}
					release.Description += notes
					release.GenerateReleaseNotes = false
				}
			}
		}
		if err := r.github.CreateRelease(context.TODO(), release); err != nil {
			return fmt.Errorf("error creating GitHub release %s: %w", releaseName, err)
		}

		if r.config.PackagesWithIndex {
			changed, err := r.commitPackage(worktree, p, releaseName)
			if err != nil {
				return err
			}
			committed = committed || changed
		}
	}
	// Publish package commits in the Pages worktree with --push or --pr.
	// Without --packages-with-index, there is nothing to publish.
	if committed && (r.config.Push || r.config.PR) {
		if err := r.pushToPagesBranch(worktree); err != nil {
			return err
		}
	}

	return nil
}

// commitPackage commits the package to the Pages worktree and reports whether
// a commit was created.
func (r *Releaser) commitPackage(worktree, packagePath, releaseName string) (bool, error) {
	pkgTargetPath := filepath.Join(worktree, filepath.Base(packagePath))
	if r.config.ReplaceExisting {
		return r.commitReplacementPackage(worktree, packagePath, releaseName)
	}
	if err := copyFile(packagePath, pkgTargetPath); err != nil {
		return false, err
	}
	if err := r.git.Add(worktree, pkgTargetPath); err != nil {
		return false, err
	}
	message, err := renderCommitMessage(r.config.PackageCommitMessage, defaultPackageCommitMessage,
		struct{ ReleaseName string }{releaseName})
	if err != nil {
		return false, err
	}
	if err := r.git.Commit(worktree, message); err != nil {
		return false, err
	}
	return true, nil
}

// commitReplacementPackage updates both the archive and its optional provenance
// in Pages, removing stale provenance when replacing a signed archive with an
// unsigned one. Identical files do not produce an empty Git commit.
func (r *Releaser) commitReplacementPackage(worktree, packagePath, releaseName string) (bool, error) {
	var changed []string
	for _, suffix := range []string{"", ".prov"} {
		source := packagePath + suffix
		target := filepath.Join(worktree, filepath.Base(source))
		incoming, err := os.ReadFile(source)
		if err != nil && (!errors.Is(err, os.ErrNotExist) || suffix == "") {
			return false, err
		}
		missing := errors.Is(err, os.ErrNotExist)
		existing, err := os.ReadFile(target)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if missing {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err := os.Remove(target); err != nil {
				return false, err
			}
		} else {
			if err == nil && bytes.Equal(incoming, existing) {
				continue
			}
			if err := copyFile(source, target); err != nil {
				return false, err
			}
		}
		changed = append(changed, target)
	}
	if len(changed) == 0 {
		return false, nil
	}
	if err := r.git.Add(worktree, changed...); err != nil {
		return false, err
	}
	message, err := renderCommitMessage(r.config.PackageCommitMessage, defaultPackageCommitMessage,
		struct{ ReleaseName string }{releaseName})
	if err != nil {
		return false, err
	}
	if err := r.git.Commit(worktree, message); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Releaser) getListOfPackages(dir string) ([]string, error) {
	return filepath.Glob(filepath.Join(dir, "*.tgz"))
}

func (r *Releaser) pushToPagesBranch(worktree string) error {
	pushURL, err := r.git.GetPushURL(r.config.Remote, r.config.Token)
	if err != nil {
		return err
	}

	if r.config.Push {
		fmt.Printf("Pushing to branch %q\n", r.config.PagesBranch)
		if err := r.git.Push(worktree, pushURL, "HEAD:refs/heads/"+r.config.PagesBranch); err != nil {
			return err
		}
	} else if r.config.PR {
		branch := fmt.Sprintf("chart-releaser-%s", randomString(16))

		fmt.Printf("Pushing to branch %q\n", branch)
		if err := r.git.Push(worktree, pushURL, "HEAD:refs/heads/"+branch); err != nil {
			return err
		}
		fmt.Printf("Creating pull request against branch %q\n", r.config.PagesBranch)
		prURL, err := r.github.CreatePullRequest(r.config.Owner, r.config.GitRepo, "Update index.yaml", branch, r.config.PagesBranch)
		if err != nil {
			return err
		}
		fmt.Println("Pull request created:", prURL)
	}

	return nil
}

func copyFile(srcFile string, dstFile string) error {
	source, err := os.Open(srcFile)
	if err != nil {
		return err
	}
	defer source.Close()

	destination, err := os.Create(dstFile)
	if err != nil {
		return err
	}
	defer destination.Close()

	_, err = io.Copy(destination, source)
	return err
}

func randomString(n int) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = letters[rand.Intn(len(letters))] // nolint: gosec
	}
	return string(b)
}
