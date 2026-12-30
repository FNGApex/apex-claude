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
  expect(body).toContain('The agent receives the file path');
  expect(body).toContain('type="password"');
  expect(body).not.toContain(request.envVar);
});
