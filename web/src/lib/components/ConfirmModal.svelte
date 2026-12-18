<script>
  import { get } from 'svelte/store';
  import { confirmState, resolveConfirm } from '#lib/confirm.js';
  import { fade } from 'svelte/transition';

  let card = null;
  let focusFrame = 0;
  const focusableSelector =
    'button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

  function onWindowKey(event) {
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      resolveConfirm(false);
      return;
    }
    if (event.key !== 'Tab' || !card) return;

    const nodes = [...card.querySelectorAll(focusableSelector)].filter(
      (el) => el.offsetParent !== null
    );
    if (nodes.length === 0) {
      event.preventDefault();
      return;
    }

    const first = nodes[0];
    const last = nodes[nodes.length - 1];
    const active = document.activeElement;
    if (event.shiftKey && (active === first || !card.contains(active))) {
      event.preventDefault();
      last.focus();
    } else if (!event.shiftKey && active === last) {
      event.preventDefault();
      first.focus();
    }
  }

  $effect(() => {
    if (!$confirmState.open || typeof window === 'undefined') return undefined;

    const previousOverflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';
    window.addEventListener('keydown', onWindowKey, true);

    focusFrame = requestAnimationFrame(() => {
      const selector = $confirmState.danger ? '[data-confirm-cancel]' : '[data-confirm-ok]';
      card?.querySelector(selector)?.focus();
    });

    return () => {
      cancelAnimationFrame(focusFrame);
      window.removeEventListener('keydown', onWindowKey, true);
      document.body.style.overflow = previousOverflow;

      // effect cleanup 刷新节拍内可能读到旧 store 闭包；微任务中读取最新状态，
      // 避免关闭后焦点归还守卫被旧 open=true 短路。
      queueMicrotask(() => {
        if (get(confirmState).open) return;
        const opener = get(confirmState).opener;
        if (opener && document.contains(opener) && opener !== document.body) {
          opener.focus();
        }
      });
    };
  });
</script>

{#if $confirmState.open}
  <div
    class="cm-backdrop"
    role="presentation"
    onclick={() => resolveConfirm(false)}
    transition:fade={{ duration: 120 }}
  >
    <div
      class="cm-card"
      bind:this={card}
      role="alertdialog"
      aria-modal="true"
      aria-label={$confirmState.title}
      onclick={(e) => e.stopPropagation()}
    >
      <h3 class="cm-title" class:danger={$confirmState.danger}>{$confirmState.title}</h3>
      {#if $confirmState.message}<p class="cm-msg">{$confirmState.message}</p>{/if}
      {#if $confirmState.impact != null}
        <div class="cm-impact">
          影响面：<b>{$confirmState.impact}</b>
          {$confirmState.impactLabel}
        </div>
      {/if}
      <div class="cm-actions">
        <button class="btn" type="button" data-confirm-cancel onclick={() => resolveConfirm(false)}>
          {$confirmState.cancelLabel}
        </button>
        <button
          class="btn {$confirmState.danger ? 'danger' : 'primary'}"
          type="button"
          data-confirm-ok
          onclick={() => resolveConfirm(true)}
        >
          {$confirmState.confirmLabel}
        </button>
      </div>
    </div>
  </div>
{/if}

<style>
  .cm-backdrop {
    position: fixed;
    inset: 0;
    z-index: 2000;
    background: rgba(0, 0, 0, 0.42);
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 20px;
  }
  .cm-card {
    width: min(420px, 100%);
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius-lg, 16px);
    box-shadow: 0 16px 48px rgba(0, 0, 0, 0.16);
    padding: 22px 22px 18px;
  }
  .cm-title {
    margin: 0 0 10px;
    font-size: 17px;
  }
  .cm-title.danger {
    color: var(--danger);
  }
  .cm-msg {
    margin: 0 0 6px;
    color: var(--text-2);
    line-height: 1.6;
    font-size: 14px;
    white-space: pre-wrap;
  }
  .cm-impact {
    margin: 10px 0 4px;
    padding: 10px 12px;
    border-radius: var(--radius, 10px);
    background: var(--surface-3);
    font-size: 14px;
  }
  .cm-impact b {
    color: var(--danger);
    font-size: 16px;
  }
  .cm-actions {
    display: flex;
    justify-content: flex-end;
    gap: 10px;
    margin-top: 16px;
  }
</style>
