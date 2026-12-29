import { build, call } from './api.js';
import { h } from './dom.js';
import { number, plural, span } from './format.js';
import { conditionOf, nodesOf, spareOf } from './members.js';
import { copyButton, empty, facts, named, section, sentenceOf, state, table, when } from './parts.js';
import { screen } from './screen.js';

// The members of the cluster, for the operator of the installation. The view only
// shows them: the command line changes them (docs/cluster-operations.md).

export const cluster = () => screen({
  title: 'Cluster',
  // The leader asks every node, and waits for one that is away.
  idle: true,
  async load({ signal }) {
    const [members, answered] = await Promise.all([membersOf(signal), build(signal)]);
    return { ...members, answered };
  },
  render: ({ overview, reason, answered }) => (overview ? whole(overview, answered) : {
    body: [empty(h('p', {}, sentenceOf(reason))), answered && about('This server', answered)],
  }),
});

// membersOf asks for the members, or says why there is nothing to ask for: the server
// runs by itself, or its cluster version is below the one that this takes.
async function membersOf(signal) {
  try {
    return { overview: await call('GET', ['admin', 'cluster', 'members'], { signal }) };
  } catch (error) {
    if (error.code === 'feature_unavailable') return { reason: error.message };
    throw error;
  }
}

function whole(overview, answered) {
  const nodes = nodesOf(overview);
  const { tone, sign, word, sentences } = conditionOf(overview, nodes);
  return {
    state: state(tone, sign, word),
    body: [
      sentences.map((sentence) => h('p', { class: 'sentence' }, sentence)),
      section('Nodes', nodeTable(nodes, overview.groups.length)),
      problemsOf(nodes),
      section('Shards', shardTable(overview.groups, nodes)),
      answered && about('The node that has answered', answered, nodes.length > 1),
    ],
  };
}

// --------------------------------------------------------------------- nodes

function roleOf({ there, votes, leads, unfinished }) {
  if (unfinished) return ['warn', 'triangle', 'Not finished'];
  if (!there) return ['bad', 'cross', 'No answer'];
  if (!votes) return ['quiet', 'clock', 'Non-voter'];
  return leads > 0 ? ['good', 'dot', 'Leader'] : ['good', 'check', 'Voter'];
}

const nodeTable = (nodes, count) => table({
  label: 'Nodes',
  rows: nodes,
  key: ({ id }) => id,
  columns: [
    { title: 'Node', cell: ({ id }) => named(id) },
    { title: 'State', kind: 'how', cell: (node) => state(...roleOf(node)) },
    { title: 'Leads', kind: 'number', cell: ({ leads }) => leads > 0 && `${number(leads)} of ${plural(count, 'shard')}` },
    { title: 'Entries behind', kind: 'number', cell: ({ behind }) => behind !== undefined && number(behind) },
    { title: 'Last contact', kind: 'number', cell: ({ lastContactMs: ago }) => ago !== undefined && `${span(ago)} ago` },
    { title: 'Raft address', kind: 'wide', cell: ({ raftAddr }) => raftAddr && named(raftAddr) },
    { title: 'HTTP address', kind: 'wide', cell: ({ httpAddr }) => httpAddr && named(httpAddr) },
  ],
});

// problemsOf has what went wrong with a node in the words of the server. They are too
// many for a cell of the table, and their end says the most.
function problemsOf(nodes) {
  const known = nodes.filter(({ problem }) => problem);
  return known.length > 0 && section('Problems', facts(known.map(({ id, problem }) => [named(id), problem])));
}

// -------------------------------------------------------------------- shards

function healthOf(shard) {
  if (!shard.leader) return ['bad', 'triangle', 'No leader'];
  const complete = shard.members.every(({ suffrage, problem }) => suffrage === 'voter' && !problem);
  return spareOf(shard) > 0 || complete ? ['good', 'dot', 'Serves'] : ['warn', 'triangle', 'Needs every node'];
}

const shardTable = (groups, nodes) => table({
  label: 'Shards',
  rows: groups,
  key: ({ group }) => String(group),
  columns: [
    { title: 'Shard', cell: ({ group }) => String(group) },
    { title: 'State', kind: 'how', cell: (shard) => state(...healthOf(shard)) },
    { title: 'Leader', kind: 'wide', cell: ({ leader }) => leader && named(leader) },
    ...nodes.filter(({ unfinished }) => !unfinished).map(({ id }) => ({
      title: `Applied by ${id}`, kind: 'number wide breaks', cell: ({ members }) => appliedBy(members.find((member) => member.id === id)),
    })),
  ],
});

const appliedBy = (member) => member?.appliedIndex !== undefined && number(member.appliedIndex);

// --------------------------------------------------------------------- build

const about = (title, answered, others) => section(
  title,
  facts([
    ['Node', answered.nodeId && named(answered.nodeId)],
    ['Version', [named(answered.version), copyButton(answered.version, 'the version')]],
    ['Commit', [named(answered.commit), copyButton(answered.commit, 'the commit')]],
    ['Built', Number.isNaN(Date.parse(answered.builtAt)) ? answered.builtAt : when(answered.builtAt)],
    ['Go', answered.goVersion && named(answered.goVersion)],
    ['Cluster version', clusterVersion(answered)],
    ['Cluster ID', answered.clusterId && [named(answered.clusterId), copyButton(answered.clusterId, 'the ID of the cluster')]],
    ['Went on without', answered.losses?.map((id, i) => [i > 0 && ', ', named(id)])],
  ]),
  others && h('p', { class: 'hint' }, 'A node knows only its own build. Open the console of another node to see the one there.'),
);

function clusterVersion({ clusterVersion: now, maxClusterVersion: most, pinnedClusterVersion: pinned }) {
  if (pinned !== undefined) return `${number(now)}, and raft.maxClusterVersion keeps it from passing ${number(pinned)}`;
  return most > now ? `${number(now)}, and this build can run at ${number(most)}` : number(now);
}
