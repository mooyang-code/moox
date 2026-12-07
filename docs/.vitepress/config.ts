import { defineConfig } from 'vitepress'

export default defineConfig({
  title: 'MooX',
  description: '面向个人的一站式量化平台',
  lang: 'zh-CN',
  base: '/moox/',
  lastUpdated: true,
  cleanUrls: true,
  ignoreDeadLinks: true,
  srcExclude: ['计划/**'],

  head: [
    ['meta', { name: 'theme-color', content: '#3c8772' }],
  ],

  themeConfig: {
    outline: {
      label: '本页目录',
      level: [2, 3],
    },

    docFooter: {
      prev: '上一页',
      next: '下一页',
    },

    lastUpdatedText: '最后更新',

    returnToTopLabel: '回到顶部',
    sidebarMenuLabel: '菜单',

    search: {
      provider: 'local',
      options: {
        translations: {
          button: {
            buttonText: '搜索',
            buttonAriaLabel: '搜索',
          },
          modal: {
            noResultsText: '无法找到相关结果',
            resetButtonTitle: '清除查询条件',
            footer: {
              selectText: '选择',
              navigateText: '切换',
            },
          },
        },
      },
    },

    sidebar: [
      {
        text: '总体',
        items: [
          { text: '文档索引', link: '/README' },
          { text: '当前实现与文档边界', link: '/实现状态' },
          { text: '总体设计', link: '/总体设计' },
          { text: '构建手册', link: '/构建手册' },
          { text: '部署与运维', link: '/部署与运维' },
          { text: '告警体系', link: '/告警体系' },
          { text: '日志体系', link: '/日志体系' },
          { text: '元数据命名规范', link: '/元数据命名规范' },
        ],
      },
      {
        text: '控制面',
        items: [
          { text: '管理后台', link: '/模块/管理后台' },
          { text: '主机网关', link: '/模块/主机网关' },
          { text: '出口代理', link: '/模块/出口代理' },
          { text: '事件总线', link: '/模块/事件总线' },
        ],
      },
      {
        text: '数据',
        items: [
          { text: '存储', link: '/模块/存储' },
          { text: '采集', link: '/模块/采集' },
          { text: '归档', link: '/模块/归档' },
        ],
      },
      {
        text: '量化',
        items: [
          { text: '因子', link: '/模块/因子' },
          { text: '策略', link: '/模块/策略' },
          { text: '策略 DSL 手册', link: '/策略DSL手册' },
          { text: '交易', link: '/模块/交易' },
        ],
      },
      {
        text: '运维与工具',
        items: [
          { text: '监控', link: '/模块/监控' },
          { text: '日志中心', link: '/模块/日志中心' },
          { text: '日志上报规范', link: '/模块/日志上报规范' },
          { text: '主机代理', link: '/模块/主机代理' },
          { text: '命令行工具', link: '/模块/命令行工具' },
          { text: '前端', link: '/模块/前端' },
          { text: '共享包', link: '/模块/共享包' },
        ],
      },
      {
        text: '审查记录',
        collapsed: true,
        items: [
          { text: '代码审查与优化建议（2026-10-10）', link: '/审查/2026-10-10代码审查' },
          { text: '采集、因子、策略代码审查（2026-10-12）', link: '/审查/2026-10-12-采集因子策略审查' },
          { text: 'Storage 读写路径审查（2026-10-16）', link: '/审查/2026-10-16-Storage读写路径审查' },
          { text: '文档与实现一致性审查（2026-10-27）', link: '/审查/2026-10-27文档与实现一致性审查' },
          { text: '设计审查（2026-11-14）', link: '/审查/2026-11-14设计审查' },
          { text: '设计审查（2026-11-27）', link: '/审查/2026-11-27设计审查' },
        ],
      },
    ],

    socialLinks: [
      { icon: 'github', link: 'https://github.com/mooyang-code/moox' },
    ],

    footer: {
      message: '基于 MIT License 发布',
      copyright: 'Copyright © 2026 mooyang-code',
    },
  },
})
