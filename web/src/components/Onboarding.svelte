<script>
  import { createEventDispatcher } from 'svelte'

  const dispatch = createEventDispatcher()

  const steps = [
    {
      title: '添加挂载点',
      desc: '打开右上角「存储」，选择 NAS 上的一个目录（如 /Volumes/USB），填写名称后保存。'
    },
    {
      title: '建立索引（可选）',
      desc: '需要智能检索或重复文件检测时，在对应面板里先执行一次索引扫描。'
    },
    {
      title: '浏览与管理',
      desc: '回到文件列表即可上传、预览、搜索，以及批量移动、重命名和删除。'
    }
  ]
</script>

<div class="onboarding">
  <div class="hero">
    <p class="eyebrow">Mini-NAS</p>
    <h1>先添加一个挂载点，再开始浏览</h1>
    <p class="lead">
      挂载点是这台 NAS 对外开放的目录。添加后即可浏览文件、上传和预览，
      并按需为图片、视频建立缩略图与检索索引。
    </p>
    <div class="actions">
      <button class="btn btn-primary" on:click={() => dispatch('addmount')}>添加挂载点</button>
      <button class="btn btn-ghost" on:click={() => dispatch('skip')}>先进入文件列表</button>
    </div>
  </div>

  <div class="steps">
    {#each steps as step, i}
      <div class="step">
        <span class="num">{i + 1}</span>
        <h3>{step.title}</h3>
        <p>{step.desc}</p>
      </div>
    {/each}
  </div>

  <p class="tip">可以添加多个挂载点，之后随时在右上角「存储」中修改。</p>
</div>

<style>
  .onboarding {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 40px;
    padding: 48px var(--page-pad);
  }

  .hero {
    max-width: 640px;
    text-align: center;
  }

  .eyebrow {
    color: var(--primary);
    font-size: 0.8rem;
    font-weight: 600;
    letter-spacing: 0.08em;
    text-transform: uppercase;
    margin-bottom: 12px;
  }

  h1 {
    font-size: clamp(1.5rem, 4vw, 2rem);
    line-height: 1.3;
    margin-bottom: 12px;
  }

  .lead {
    color: var(--text2);
    font-size: 0.95rem;
    line-height: 1.7;
    margin-bottom: 24px;
  }

  .actions {
    display: flex;
    align-items: center;
    justify-content: center;
    flex-wrap: wrap;
    gap: 12px;
  }

  .steps {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 16px;
    width: 100%;
    max-width: 880px;
  }

  .step {
    position: relative;
    padding: 20px;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  .num {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 24px;
    height: 24px;
    margin-bottom: 12px;
    border-radius: 50%;
    background: rgba(59,130,246,0.12);
    color: var(--primary);
    font-size: 0.8rem;
    font-weight: 600;
  }

  .step h3 {
    font-size: 0.95rem;
    margin-bottom: 8px;
  }

  .step p {
    color: var(--text2);
    font-size: 0.85rem;
    line-height: 1.6;
  }

  .tip {
    color: var(--text2);
    font-size: 0.8rem;
    text-align: center;
  }

  @media (max-width: 768px) {
    .onboarding {
      justify-content: flex-start;
      gap: 28px;
      padding: 32px var(--page-pad);
    }

    .steps {
      grid-template-columns: 1fr;
      gap: 10px;
    }

    .actions {
      flex-direction: column;
      align-items: stretch;
    }
  }
</style>
