import type { Config } from '@docusaurus/types';
import type * as Preset from '@docusaurus/preset-classic';
import { themes as prismThemes } from 'prism-react-renderer';

const REPO_URL = 'https://github.com/alanhakhyeonsong/grimoire';

const config: Config = {
  title: 'Grimoire',
  tagline: '마크다운 KB 를 원본으로 두는 개인 지식베이스 MCP 서버',
  favicon: 'img/favicon.svg',

  // github.io 프로젝트 사이트. 사용자 도메인을 쓰지 않으므로 baseUrl 은 저장소 이름이다
  url: 'https://alanhakhyeonsong.github.io',
  baseUrl: '/grimoire/',
  organizationName: 'alanhakhyeonsong',
  projectName: 'grimoire',
  trailingSlash: true,

  onBrokenLinks: 'throw',
  onBrokenAnchors: 'throw',

  i18n: {
    defaultLocale: 'ko',
    locales: ['ko'],
  },

  markdown: {
    // .md 는 CommonMark 로 읽는다. 원고가 GitHub 렌더링 기준이라 MDX 문법({ }, < >)과 충돌하지 않게 한다
    format: 'detect',
    mermaid: true,
    hooks: {
      onBrokenMarkdownLinks: 'throw',
    },
  },
  themes: [
    '@docusaurus/theme-mermaid',
    [
      '@easyops-cn/docusaurus-search-local',
      {
        // 원고가 site/ 밖(..)에 있어 플러그인의 docsDir 해시 스캔이 node_modules 까지 훑는다. 해시를 끄고 Pages 기본 캐시(10분)에 맡긴다
        hashed: false,
        language: ['ko', 'en'],
        indexBlog: false,
        docsRouteBasePath: '/',
        highlightSearchTermsOnTargetPage: true,
      },
    ],
  ],

  plugins: [
    // theme-mermaid 3.10.2 는 선택 패키지 @mermaid-js/layout-elk 가 없으면 클라이언트 번들 해석에서 실패한다.
    // ELK 레이아웃은 쓰지 않으므로 빈 모듈로 막는다 (telos guide-site 와 같은 우회)
    () => ({
      name: 'grimoire-no-mermaid-elk',
      configureWebpack: () => ({
        resolve: { alias: { '@mermaid-js/layout-elk': false } },
      }),
    }),
  ],

  presets: [
    [
      'classic',
      {
        docs: {
          // 원고 단일 원본: 저장소 루트의 README.md 와 docs/*.md 를 그대로 읽는다 (사이트로 복사하지 않는다).
          // GitHub 에서 쓰던 상대 링크(./docs/design.md, ../README.md)가 그대로 동작한다
          path: '..',
          include: ['README.md', 'docs/**/*.md'],
          // docs/plans/ 는 gitignore 된 개인 계획 문서다. 로컬 빌드에서도 섞이지 않게 막는다
          exclude: ['docs/plans/**'],
          routeBasePath: '/',
          sidebarPath: './sidebars.ts',
          showLastUpdateTime: true,
          editUrl: ({ docPath }) => `${REPO_URL}/edit/main/${docPath}`,
        },
        blog: false,
        theme: {
          customCss: './src/css/custom.css',
        },
      } satisfies Preset.Options,
    ],
  ],

  themeConfig: {
    colorMode: {
      defaultMode: 'light',
      respectPrefersColorScheme: true,
    },
    navbar: {
      title: 'Grimoire',
      logo: { alt: 'Grimoire', src: 'img/favicon.svg' },
      items: [
        { type: 'docSidebar', sidebarId: 'docs', position: 'left', label: '문서' },
        { href: `${REPO_URL}/discussions`, label: 'Discussions', position: 'right' },
        { href: REPO_URL, label: 'GitHub', position: 'right' },
      ],
    },
    footer: {
      style: 'light',
      copyright: 'Grimoire 개인 프로젝트. 문서 원본은 GitHub 저장소의 README.md 와 docs/ 입니다.',
    },
    mermaid: {
      theme: { light: 'neutral', dark: 'dark' },
    },
    prism: {
      theme: prismThemes.github,
      darkTheme: prismThemes.dracula,
      additionalLanguages: ['bash', 'json', 'yaml', 'go', 'makefile'],
    },
  } satisfies Preset.ThemeConfig,
};

export default config;
