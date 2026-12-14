const assert = require('node:assert/strict');
const { test } = require('node:test');
const { Manifest, setLogger } = require('release-please');

const config = require('../../release-please-config.json');
const versions = require('../../.release-please-manifest.json');
const manifestFile = '.release-please-manifest.json';
const previousSha = 'a'.repeat(40);
const changeSha = 'b'.repeat(40);
const mergeSha = 'c'.repeat(40);

function tag(path, version) {
  return `${path === '.' ? '' : `${path}/`}v${version}`;
}

function nextPatch(version) {
  const [major, minor, patch] = version.split('.').map(Number);
  return `${major}.${minor}.${patch + 1}`;
}

test('merged release PRs tag exactly the changed modules, including core-only releases', async () => {
  setLogger({ ...console, debug() {}, info() {}, trace() {}, warn() {} });

  for (const { files, paths } of [
    { files: ['cmd/aicheck/main.go'], paths: ['cmd/aicheck'] },
    { files: ['ai_emit.go', 'rudderopenai/openai.go'], paths: ['.', 'rudderopenai'] },
    { files: ['rudderopenaiv4/openai.go', 'rudderanthropicv2/anthropic.go'], paths: ['rudderopenaiv4', 'rudderanthropicv2'] },
    { files: ['ai_emit.go'], paths: ['.'] },
  ]) {
    let manifestJson = JSON.stringify(versions);
    let mergedPullRequest;
    const requestedTags = [];
    const github = {
      repository: { owner: 'rudderlabs', repo: 'ai-sdk-go' },
      async getFileJson(file) {
        if (file === 'release-please-config.json') return config;
        assert.equal(file, manifestFile);
        return JSON.parse(manifestJson);
      },
      async *releaseIterator() {
        for (const [path, version] of Object.entries(versions)) {
          yield { tagName: tag(path, version), sha: previousSha };
        }
      },
      async *tagIterator() {},
      async *mergeCommitIterator() {
        yield { sha: changeSha, message: 'fix: regression fixture', files };
        yield { sha: previousSha, message: 'chore: previous release', files: ['CHANGELOG.md'], pullRequest: { number: 1, body: '' } };
      },
      async *pullRequestIterator(branch, state) {
        assert.equal(branch, 'main');
        assert.equal(state, 'MERGED');
        yield mergedPullRequest;
      },
      async createRelease(release) {
        assert.equal(release.sha, mergeSha);
        const tagName = release.tag.toString();
        requestedTags.push(tagName);
        return { tagName, url: `https://example.invalid/releases/tag/${tagName}` };
      },
      async commentOnIssue() {},
      async removeIssueLabels() {},
      async addIssueLabels() {},
    };

    const beforeMerge = await Manifest.fromManifest(github, 'main');
    const pullRequests = await beforeMerge.buildPullRequests();
    assert.equal(pullRequests.length, 1, `release PR for ${paths.join(', ')}`);
    const [pullRequest] = pullRequests;
    const manifestUpdate = pullRequest.updates.find(update => update.path === manifestFile);
    manifestJson = manifestUpdate.updater.updateContent(manifestJson);
    mergedPullRequest = {
      number: 2,
      sha: mergeSha,
      title: pullRequest.title.toString(),
      body: pullRequest.body.toString(),
      headBranchName: pullRequest.headRefName,
      labels: pullRequest.labels,
    };

    const afterMerge = await Manifest.fromManifest(github, 'main');
    await afterMerge.createReleases();
    const expectedTags = paths.map(path => tag(path, versions[path] ? nextPatch(versions[path]) : '0.1.0'));
    assert.deepEqual(requestedTags.sort(), expectedTags.sort(), `tags for ${paths.join(', ')}`);
  }
});
