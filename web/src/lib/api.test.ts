// SPDX-License-Identifier: Apache-2.0
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, setDemoMode } from './api';
import { DEMO_JOBS } from './demoData';

describe('Monitor data sources', () => {
  const fetchMock = vi.fn<typeof fetch>();
  beforeEach(() => {
    vi.stubGlobal('window', {
      setTimeout, clearTimeout,
      localStorage: { getItem: (key: string) => key === 'rayflock.auth.token' ? 'rf_cli_test' : null },
    });
    vi.stubGlobal('fetch', fetchMock);
  });
  afterEach(() => {
    setDemoMode(false);
    fetchMock.mockReset();
    vi.unstubAllGlobals();
  });

  it.each([401, 500, 503])('propagates HTTP %i for real actions and previews', async (status) => {
    fetchMock.mockImplementation(async () => Response.json({ message: 'denied' }, { status }));
    await expect(api.getHealth()).rejects.toMatchObject({ status });
    await expect(api.createJob(DEMO_JOBS[0])).rejects.toMatchObject({ status });
    await expect(api.createRenderSet({ name: 'set', base_job: DEMO_JOBS[0], variants: [] }))
      .rejects.toMatchObject({ status });
    await expect(api.fetchArtifact('job', 'preview')).rejects.toMatchObject({ status });
    expect(api.getDemoAuditEvents()).toEqual([]);
  });

  it('requires explicit demo opt-in and makes no real calls in demo', async () => {
    fetchMock.mockRejectedValue(new TypeError('network down'));
    await expect(api.createJob(DEMO_JOBS[0])).rejects.toThrow('network down');
    setDemoMode(true);
    expect((await api.createJob(DEMO_JOBS[0])).demoMode).toBe(true);
    expect((await api.listNodes()).demoMode).toBe(true);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    setDemoMode(false);
    await expect(api.getHealth()).rejects.toThrow('network down');
  });

  it('fetches thumbnail bytes with a bearer header and no token in the URL', async () => {
    fetchMock.mockResolvedValue(new Response('preview'));
    const signal = new AbortController().signal;
    const blob = await api.fetchArtifact('job', 'frame 1.png', signal);
    expect(await blob.text()).toBe('preview');
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/jobs/job/artifacts/frame%201.png',
      { headers: { Authorization: 'Bearer rf_cli_test' }, signal });
  });
});
