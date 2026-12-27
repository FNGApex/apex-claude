<script lang="ts">
  import HtmlPreviewPane from './HtmlPreviewPane.svelte';
  import { formatError, type BackendClient } from './backend';

  interface Props {
    client: BackendClient;
    previewId: string;
    title?: string;
    onClose?: () => void;
    onLabelChange?: (label: string) => void;
  }

  let { client, previewId, title, onClose, onLabelChange }: Props = $props();

  let srcdoc = $state('');
  let bytes = $state(0);
  let resolvedTitle = $state('');
  let error = $state('');

  async function load(): Promise<void> {
    error = '';
    try {
      const [meta, doc] = await Promise.all([
        client.getHTMLPreview(previewId),
        client.renderHTMLPreview(previewId),
      ]);
      resolvedTitle = meta.title || title || 'HTML Preview';
      bytes = meta.bytes || doc.length;
      srcdoc = doc;
      onLabelChange?.(resolvedTitle);
    } catch (err) {
      error = formatError(err);
    }
  }

  $effect(() => {
    const _id = previewId;
    void _id;
    void load();
  });
</script>

{#if error}
  <div style="padding:12px;color:#fca5a5;font-size:12px;">HTML preview error: {error}</div>
{:else}
  <HtmlPreviewPane
    title={resolvedTitle || title || 'HTML Preview'}
    {previewId}
    {srcdoc}
    {bytes}
    onRefresh={() => void load()}
    {onClose}
  />
{/if}
