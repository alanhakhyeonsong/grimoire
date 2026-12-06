import type { SidebarsConfig } from '@docusaurus/plugin-content-docs';

// 문서 id 는 저장소 루트 기준 경로다 (docusaurus.config.ts 의 docs.path: '..')
const sidebars: SidebarsConfig = {
  docs: [
    { type: 'doc', id: 'README', label: '소개와 사용법' },
    { type: 'doc', id: 'docs/configuration', label: '설정 가이드' },
    { type: 'doc', id: 'docs/use-cases', label: '활용 사례' },
    { type: 'doc', id: 'docs/design', label: '설계서' },
  ],
};

export default sidebars;
