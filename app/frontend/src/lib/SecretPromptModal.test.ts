import { render } from 'svelte/server';
import { expect, it } from 'vitest';
import SecretPromptModal from './SecretPromptModal.svelte';

it('explains file access and ignores legacy environment metadata', () => {
  const request = {
    id: 'request-124',
    label: 'Deploy token',
    prompt: 'Authorize the deployment',
    delivery: 'file' as const,
    envVar: 'OBSOLETE_TOKEN_NAME',
  };
  const { body } = render(SecretPromptModal, {
    props: { request, onSubmit: () => {}, onDeny: () => {} },
  });

  expect(body).toContain('Temporary file');
  expect(body).toContain('The agent receives only the file path');
  expect(body).toContain('Commands with permission can read the secret');
  expect(body).toContain('15 minutes after creation or sooner if the session ends or ApexCode closes');
  expect(body).not.toMatch(/vault/i);
  expect(body).toContain('type="password"');
  expect(body).not.toContain(request.envVar);
});
