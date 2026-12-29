import { number, seconds } from './format.js';
import { checkField, choiceField, numberField, numbersField, textField } from './form.js';
import { facts, link, named, section, when } from './parts.js';
import { can } from './session.js';

// The policy of a queue. A topic says it for its own queue, and each of its
// subscriptions for the one it has. Here it is shown as facts, and as the fields of a
// form.

// governs says whether the token may change one. Whoever may read the queues may see it.
export const governs = () => can('codeq:admin');

const growths = [
  ['fixed', 'the same each time'],
  ['linear', 'grows by the first one each time'],
  ['exponential', 'doubles each time'],
  ['exp_full_jitter', 'doubles each time, and a random part of it counts'],
  ['exp_equal_jitter', 'doubles each time, and half of it is random'],
];

// --------------------------------------------------------------------- facts

const retryOf = ({ policy, baseSeconds, maxSeconds }) => (
  `${seconds(baseSeconds)} at first, ${growths.find(([name]) => name === policy)?.[1] ?? policy}, ${seconds(maxSeconds)} at most`
);

export const deliveryOf = (policy) => section('Delivery', facts([
  ['Priorities', policy.priorityTiers.join(', ')],
  ['Attempts', number(policy.maxAttempts)],
  ['Wait before the next attempt', policy.retry ? retryOf(policy.retry) : 'as the server has it'],
  ['Dead letters', policy.deadLetterTopicRef
    ? ['stay here, and a new task goes to ', link('topics', { name: policy.deadLetterTopicRef }, named(policy.deadLetterTopicRef))]
    : 'stay here'],
]));

export function limitsOf(policy) {
  const unlimited = 'no limit';
  const { maxConsumers, maxDispatchPerSecond: rate, dispatchBurst: burst, maxInFlightPerKey: perKey } = policy;
  return section('Limits', facts([
    ['Tasks in progress', maxConsumers ? `at most ${number(maxConsumers)} at once` : unlimited],
    ['Tasks per second', rate ? `at most ${number(rate)}${burst ? `, ${number(burst)} at once after a quiet time` : ''}` : unlimited],
    ['Tasks of one concurrency key', policy.ordered ? 'one at a time, in the order of their creation' : `${number(perKey || 1)} at once, unless the task says otherwise`],
  ]));
}

export const keptOf = (policy) => section('Kept after the end', facts(policy.absoluteExpiry
  ? [
    ['Every task', `until its deadline, which is at most ${seconds(policy.retentionSeconds)} after its creation`],
    ['Older tasks', policy.visibilityFloor && ['hidden if created before ', when(policy.visibilityFloor)]],
  ]
  : [
    ['Finished tasks', policy.retentionSeconds ? seconds(policy.retentionSeconds) : '1 day, as the server has it'],
    ['Dead letters', policy.dlqRetentionSeconds ? seconds(policy.dlqRetentionSeconds) : '14 days, as the server has it'],
  ]));

// ---------------------------------------------------------------------- form

const usual = { priorityTiers: [0, 1, 2, 3, 4, 5, 6, 7, 8, 9], maxAttempts: 5 };

// fieldsOf makes the groups of a form over a policy, or over a new one. priorities
// says what the priorities are for.
export function fieldsOf(policy = usual, priorities = 'The ones a task of this queue may have, from 0 to 9. The highest one is claimed first.') {
  const retry = policy.retry ?? {};
  return [
    ['Delivery',
      numbersField('priorityTiers', 'Priorities', policy.priorityTiers, priorities, { required: true }),
      numberField('maxAttempts', 'Attempts', policy.maxAttempts, 'How often a task runs before it is a dead letter, unless the task says otherwise.', { required: true, min: '1', max: '100' }),
      choiceField('retry.policy', 'Wait before the next attempt', retry.policy ?? '', [['', 'as the server has it'], ...growths]),
      numberField('retry.baseSeconds', 'First wait, in seconds', retry.baseSeconds),
      numberField('retry.maxSeconds', 'Longest wait, in seconds', retry.maxSeconds),
      textField('deadLetterTopicRef', 'Topic for its dead letters', policy.deadLetterTopicRef, 'Optional. The queue of that topic gets a new task for each dead letter of this one.', { maxlength: '63' }),
    ],
    ['Limits',
      numberField('maxConsumers', 'Tasks in progress at once', policy.maxConsumers, 'Empty is no limit.', { max: '10000' }),
      numberField('maxDispatchPerSecond', 'Tasks per second', policy.maxDispatchPerSecond, 'Empty is no limit. 0.5 is one task every two seconds.', { max: '100000', step: 'any' }),
      numberField('dispatchBurst', 'Tasks at once after a quiet time', policy.dispatchBurst, 'Only with a limit per second. Empty is what one second allows.', { max: '100000' }),
      numberField('maxInFlightPerKey', 'Tasks of one concurrency key at once', policy.maxInFlightPerKey, 'For a task that does not say it itself. Empty is 1.', { max: '10000' }),
      checkField('ordered', 'Run the tasks of a concurrency key in the order of their creation', policy.ordered, 'The queue can have only one priority then.'),
    ],
    ['Kept after the end',
      numberField('retentionSeconds', 'Finished tasks, in seconds', policy.retentionSeconds, policy.absoluteExpiry
        ? 'This topic keeps every task until its deadline, and this is the longest one that a task may ask for.'
        : 'Empty is 1 day.'),
      numberField('dlqRetentionSeconds', 'Dead letters, in seconds', policy.dlqRetentionSeconds, policy.absoluteExpiry
        ? 'It has no meaning in a topic that keeps every task until its deadline.'
        : 'Empty is 14 days.'),
    ],
  ];
}

// policyFrom makes a policy of the values of those fields. What has no field stays as
// it is in the latest one.
export function policyFrom({ 'retry.policy': growth, 'retry.baseSeconds': baseSeconds, 'retry.maxSeconds': maxSeconds, ...values }, latest) {
  const retry = growth || baseSeconds || maxSeconds ? { policy: growth, baseSeconds, maxSeconds } : undefined;
  return { ...latest, ...values, retry };
}
