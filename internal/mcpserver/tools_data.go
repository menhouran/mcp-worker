package mcpserver

// toolsStr 是 tools/list 的工具定义（按工具名字母序排列）。
// 4 个工具：exa_web_search、keenable_web_search、web_fetch、web_search。
const toolsStr = `[
  {
    "name": "exa_web_search",
    "description": "全网检索，返回按相关性排序的页面清单，每条带标题、URL 与 highlights 摘要。\n\n擅长英文内容、官方文档与技术资料。查询写法：描述你想要的页面，不要堆叠关键词，例如「对比 React 与 Vue 性能的博客文章」而非「React vs Vue」。\n\n不生成答案；需要结论时用 web_search。摘要不足以判断时，用 web_fetch 打开相关 URL 取全文。",
    "inputSchema": {
      "type": "object",
      "required": [
        "query"
      ],
      "properties": {
        "query": {
          "type": "string",
          "description": "检索词。描述理想的页面，不要堆叠关键词。可内联 category:people 或 category:company 限定数据类别，例如「category:people John Doe software engineer」。"
        },
        "objective": {
          "type": "string",
          "default": null,
          "description": "本轮检索的目标：哪些文档应当排在前列、哪些应当排除、需要取得哪些具体事实或数字。用于多步或含糊的检索。"
        },
        "numResults": {
          "type": "integer",
          "minimum": 1,
          "maximum": 10,
          "default": 10,
          "description": "返回条数，1–10，默认 10。"
        },
        "excludeDomains": {
          "type": "array",
          "items": {
            "type": "string"
          },
          "default": null,
          "description": "排除这些域名或路径，写法同 includeDomains。"
        },
        "includeDomains": {
          "default": null,
          "type": "array",
          "items": {
            "type": "string"
          },
          "description": "只返回来自这些域名或路径的结果。每项可为主机名（example.com）、带路径前缀的主机名（example.com/docs）或通配子域（*.example.com）。按域名筛选用本字段，不要在 query 里写 site:。"
        }
      }
    },
    "annotations": {
      "readOnlyHint": true,
      "openWorldHint": true
    }
  },
  {
    "name": "keenable_web_search",
    "description": "全网检索，返回带 URL、标题与摘要的排序结果，每条带发布时间。\n\n擅长中文内容、社区讨论与近期资讯。语义索引：用自然语言描述你想要的页面，不要堆叠关键词。运算符只有三种：引号短语表示精确措辞，site: 限定一个或多个站点，- 排除某个词、短语或站点。\n\n结果只是摘要，需要页面全文时调用 web_fetch。",
    "inputSchema": {
      "type": "object",
      "required": [
        "query"
      ],
      "properties": {
        "query": {
          "type": "string",
          "description": "检索词。用自然语言描述你想要的页面，不要堆叠关键词。运算符：引号短语表示精确措辞，site: 限定站点，- 排除某个词、短语或站点。"
        },
        "objective": {
          "type": "string",
          "default": null,
          "description": "本次检索的目的，一到三句话：query 遗漏了什么（是谁、在哪、何时、哪些来源算数），以及此前检索已发现什么。不要重复问题本身，不要包含个人或机密信息。多步或含糊的检索用它。影响排序，不影响召回，关键措辞仍要写在 query 里。"
        },
        "site": {
          "type": "string",
          "default": null,
          "description": "只返回单个站点的结果。包含其子域（python.org 也匹配 docs.python.org），开头的 www. 会被忽略，带路径可进一步收窄（github.com/microsoft）。多个站点请在 query 里写 site:；排除站点用 exclude_domains。"
        },
        "max_results": {
          "type": "integer",
          "minimum": 1,
          "maximum": 50,
          "default": 10,
          "description": "返回条数，1 到 50，默认 10。匹配页面不足或被排除条件过滤时会少于该数。只返回一页，没有分页：需要更多请收窄 query 或另行检索。"
        },
        "exclude_domains": {
          "type": "array",
          "items": {
            "type": "string"
          },
          "default": null,
          "description": "不返回来自这些主机的任何结果，同时排除其所有子域。要排除整个公共后缀，前面加点号：.gov。无法解析为主机的条目（如路径或通配符）会返回 400。"
        },
        "published_after": {
          "default": null,
          "type": "string",
          "description": "只保留发布时间在此时间点及之后的页面。设置后会排除没有已知发布时间的页面。可写日期（2026-01-01）、时间戳，或 7d 这类相对区间，从请求时刻倒推。"
        }
      }
    },
    "annotations": {
      "readOnlyHint": true,
      "openWorldHint": true
    }
  },
  {
    "name": "web_fetch",
    "description": "读取网页或 PDF，返回干净的 markdown；设置 prompt 时只返回其中所要求的部分。读取的是页面当前内容，不会返回缓存的旧版本。\n\n一次可读 1 到 20 个 URL。maxChars 是整次调用的总字符预算，平均分给每个 URL。\n\n每页带 truncated（正文在 maxChars 处被截断）与 total_chars（完整长度）；stale 为 true 表示内容可能不是最新。引用或依据页面内容行动前，先检查这两个标记。",
    "inputSchema": {
      "type": "object",
      "required": [
        "urls"
      ],
      "properties": {
        "urls": {
          "type": "array",
          "items": {
            "type": "string"
          },
          "minItems": 1,
          "maxItems": 20,
          "description": "要读取的网页或 PDF 地址，1 到 20 个。重复的地址会被去重。"
        },
        "maxChars": {
          "type": "integer",
          "minimum": 1,
          "default": 20000,
          "description": "整次调用的正文字符预算，平均分给每个 URL（20 页即每页 1,000）。超出部分被截断并以 ... 结尾，页面的 truncated 为 true。默认 20,000。"
        },
        "prompt": {
          "default": null,
          "type": "string",
          "description": "要从页面中提取什么，最多 2,000 字符。设置后只返回提取结果，不返回整页内容。"
        }
      }
    },
    "annotations": {
      "readOnlyHint": true,
      "openWorldHint": true
    }
  },
  {
    "name": "web_search",
    "description": "直接回答一个问题，返回带引用的总结与引用列表。返回的是转述而非原文。\n\n需要结论而不是页面清单时用它；要页面清单用 exa_web_search；要核对引用或取逐字精确的值（常量、版本号、日期、API 字段名），用 web_fetch 打开原页面。",
    "inputSchema": {
      "type": "object",
      "required": [
        "query"
      ],
      "properties": {
        "query": {
          "type": "string",
          "description": "自然语言的问题或指令。每次调用只问一个问题。"
        }
      }
    },
    "annotations": {
      "readOnlyHint": true,
      "openWorldHint": true
    }
  }
]`

// The retired tool definitions (17-tool era and the removed Exa scraper) are
// archived under examples/legacy-tools/, not kept here: tools/list and
// isKnownTool never saw them, so they cost nothing to move and .go files stay
// free of dead schema.
