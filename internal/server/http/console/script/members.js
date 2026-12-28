import { number, plural } from './format.js';

// How the nodes and the shards of a cluster are doing, from what its leader says
// about the members of each shard (docs/cluster-operations.md).

// How long ago a member may have answered the leader and still count as there, in
// milliseconds. The leader asks several times a second.
const patience = 5000;

// isThere says whether a member answers. What the leader of its shard hears from it
// counts. When nobody could ask that leader, it is whether the member has said how far
// it is.
const isThere = ({ leader, lastContactMs, problem }) => leader || (lastContactMs === undefined ? !problem : lastContactMs < patience);

const isVoter = ({ suffrage }) => suffrage === 'voter';

// spareOf says how many voters a shard can lose before it stops. A majority of all
// of them has to answer, so it is less than nothing when that is not so now.
export function spareOf({ members }) {
  const voters = members.filter(isVoter);
  return voters.filter(isThere).length - (Math.floor(voters.length / 2) + 1);
}

// nodesOf puts together what each shard says about a node.
export function nodesOf({ groups, leftover = [] }) {
  const nodes = new Map();
  for (const { leader, members } of groups) {
    const ahead = members.find(({ id }) => id === leader)?.appliedIndex;
    for (const member of members) {
      const { id, raftAddr, httpAddr, problem, appliedIndex, lastContactMs } = member;
      if (!nodes.has(id)) nodes.set(id, { id, raftAddr, httpAddr, problem, there: false, votes: true, leads: 0 });
      const node = nodes.get(id);
      node.there ||= isThere(member);
      node.votes &&= isVoter(member);
      if (id === leader) {
        node.leads += 1;
        continue;
      }
      if (ahead !== undefined && appliedIndex !== undefined) node.behind = Math.max(node.behind ?? 0, ahead - appliedIndex);
      if (lastContactMs !== undefined) node.lastContactMs = Math.max(node.lastContactMs ?? 0, lastContactMs);
    }
  }
  const rest = leftover.filter(({ id }) => !nodes.has(id)).map((member) => ({ ...member, unfinished: true }));
  return [...nodes.values(), ...rest].sort((a, b) => a.id.localeCompare(b.id, 'en', { numeric: true }));
}

const listed = new Intl.ListFormat('en-US');

const names = (nodes) => listed.format(nodes.map(({ id }) => id));

const shards = (groups) => (groups.length === 1 ? `Shard ${groups[0].group}` : `Shards ${listed.format(groups.map(({ group }) => String(group)))}`);

// conditionOf says how a cluster is doing: a sign and a word for the worst of it, and
// a sentence for each thing that somebody may have to do something about.
export function conditionOf(overview, nodes) {
  const found = [...failures(overview, nodes), ...changes(overview, nodes)];
  if (found.length === 0) return { tone: 'good', sign: 'dot', word: 'Healthy', sentences: [healthy(overview, nodes)] };
  const { tone, sign, word } = found[0];
  return { tone, sign, word, sentences: found.map(({ sentence }) => sentence) };
}

const stopped = 'Nobody can write to it, and no worker gets a task of it.';

// failures lists what keeps the cluster from serving, or soon may.
function failures({ groups, recovery, awaited = [] }, nodes) {
  const found = [];
  const headless = groups.filter(({ leader }) => !leader);
  if (awaited.length > 0) {
    found.push({ tone: 'bad', sign: 'triangle', word: 'Waits for others', sentence: `The cluster goes on without the nodes that it has lost once ${listed.format(awaited)} do so too. Start them again.` });
  } else if (headless.length > 0) {
    const which = headless.length === groups.length && groups.length > 1 ? 'No shard has a leader.' : `${shards(headless)} ${headless.length === 1 ? 'has' : 'have'} no leader.`;
    found.push({ tone: 'bad', sign: 'triangle', word: 'No leader', sentence: `${which} ${headless.length === 1 ? stopped : stopped.replaceAll(' it', ' them')} The nodes elect one within seconds while most of them run. If it takes longer, most of them are lost: "When the quorum is lost for good" in docs/cluster-operations.md says what to do.` });
  }
  if (recovery) {
    found.push({ tone: 'warn', sign: 'triangle', word: 'Waits for a restart', sentence: `${recovery.restart} leaves ${listed.format(recovery.lost)} behind when it starts the next time, and goes on with ${listed.format(recovery.stay)}. Start it again within the hour. The lost nodes must never come back with the data they had.` });
  }
  const away = nodes.filter(({ there, unfinished }) => !there && !unfinished);
  if (away.length > 0) {
    found.push({ tone: 'warn', sign: 'triangle', word: away.length === 1 ? 'A node is away' : 'Nodes are away', sentence: `${names(away)} ${away.length === 1 ? 'does' : 'do'} not answer. ${tolerance(groups, 'more')}` });
  }
  return found;
}

// changes lists what somebody has begun, or the cluster itself.
function changes({ groups }, nodes) {
  const found = [];
  const unfinished = nodes.filter((node) => node.unfinished);
  const voteless = nodes.filter(({ votes, unfinished: left }) => !votes && !left);
  const leaders = nodes.filter(({ leads }) => leads > 0);
  if (unfinished.length > 0) {
    found.push({ tone: 'warn', sign: 'triangle', word: 'A change is not finished', sentence: `The cluster knows ${names(unfinished)}, but no shard does: adding or removing it was interrupted. Repeat the command, or remove the node.` });
  }
  if (voteless.length > 0) {
    found.push({ tone: 'quiet', sign: 'clock', word: 'Changes its members', sentence: `${names(voteless)} ${voteless.length === 1 ? 'has' : 'have'} no vote: somebody adds or removes it. If that takes long, repeat the command.` });
  }
  if (leaders.length > 1) {
    found.push({ tone: 'quiet', sign: 'clock', word: `${number(leaders.length)} nodes lead`, sentence: `${names(leaders)} lead ${plural(groups.length, 'shard')} between them, and a worker that asks one of them over HTTP gets the tasks of its shards only. After some seconds one node leads all of them again, unless raft.keepLeadersTogether is false.` });
  }
  return found;
}

const healthy = ({ groups }, nodes) => (nodes.length === 1
  ? `${nodes[0].id} is the only node, and nothing goes on without it.`
  : `All ${number(nodes.length)} nodes answer, and ${names(nodes.filter(({ leads }) => leads > 0))} leads every shard. ${tolerance(groups, 'of them')}`);

// tolerance says how many nodes can still be lost: so many more, or of them.
function tolerance(groups, which) {
  const spare = Math.min(...groups.map(spareOf));
  if (spare < 0) return 'Those that are left are no majority, so the cluster takes no writes.';
  if (spare === 0) return `The cluster stops when one ${which} is lost.`;
  return `The cluster goes on when ${spare === 1 ? 'one' : number(spare)} ${which} ${spare === 1 ? 'is' : 'are'} lost.`;
}
