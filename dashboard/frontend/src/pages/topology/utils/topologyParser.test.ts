import { describe, expect, it } from 'vitest'

import { getDecisionReachability } from '../topologyGraph'
import { parseConfigToTopology } from './topologyParser'

describe('parseConfigToTopology rules', () => {
  it('keeps a single root condition instead of drawing a fallback', () => {
    const topology = parseConfigToTopology({
      routing: {
        signals: { jailbreak: [{ name: 'prompt_injection' }] },
        decisions: [
          {
            name: 'guard',
            priority: 120,
            rules: { type: 'jailbreak', name: 'prompt_injection' },
            modelRefs: [{ model: 'safe' }],
          },
          { name: 'default', priority: 1, rules: {}, modelRefs: [{ model: 'safe' }] },
        ],
      },
      providers: { models: [{ name: 'safe' }] },
    })
    const signals = new Set(topology.signals.map((signal) => `${signal.type}:${signal.name}`))
    const [guard, fallback] = topology.decisions

    expect(guard.rules).toEqual({
      operator: 'AND',
      conditions: [{ type: 'jailbreak', name: 'prompt_injection' }],
    })
    expect(getDecisionReachability(guard, signals)).toEqual({
      isFallback: false,
      isUnreachable: false,
    })
    expect(fallback.rules).toEqual({ operator: 'AND', conditions: [] })
    expect(getDecisionReachability(fallback, signals).isFallback).toBe(true)
  })
})

it('lists extension signals using the runtime catalog collection and label', () => {
  const topology = parseConfigToTopology({
    signal_extensions: [
      { type: 'prefix', collection: 'prefixes', display_name: 'Prompt prefixes' },
    ],
    routing: {
      signals: {
        prefixes: [{ name: 'greeting', prefix: 'hello' }],
        misspelled: [{ name: 'ignored' }],
      },
    },
  })
  expect(topology.signals).toEqual([
    {
      type: 'prefix',
      name: 'greeting',
      familyLabel: 'Prompt prefixes',
      latency: 'Varies',
      config: { prefix: 'hello' },
    },
  ])
})
