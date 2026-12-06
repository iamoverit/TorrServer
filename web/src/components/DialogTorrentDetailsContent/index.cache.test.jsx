import ReactDOM from 'react-dom'
import { act, Simulate } from 'react-dom/test-utils'
import axios from 'axios'
import { QueryClient, QueryClientProvider } from 'react-query'
import { ThemeProvider } from 'styled-components'
import { cacheHost } from 'utils/Hosts'
import getStyledComponentsTheme from 'style/getStyledComponentsTheme'
import { WORKING } from 'torrentStates'

import DialogTorrentDetailsContent from './index'

jest.mock('axios', () => ({ post: jest.fn() }))
jest.mock('i18n', () => ({ t: key => key }))
jest.mock('react-i18next', () => ({ useTranslation: () => ({ t: key => key }) }))
jest.mock('components/App', () => ({
  DarkModeContext: jest.requireActual('react').createContext({ isDarkMode: false }),
}))
jest.mock('./customHooks', () => ({
  useUpdateCache: () => mockCache,
  useGetSettings: () => ({ PreloadCache: 50 }),
}))
jest.mock('./TorrentCache', () => () => null)
jest.mock('./TorrentFunctions', () => () => null)
jest.mock('./Table', () => () => null)
jest.mock('./DetailedView', () => () => null)

const torrent = {
  hash: 'test-hash',
  title: 'Sample',
  name: 'Sample',
  stat: WORKING,
  file_stats: [{ id: 21, path: 'Sample/notes.txt', length: 10 }],
}

let container
let queryClient
let mockCache

const render = () =>
  act(() => {
    ReactDOM.render(
      <QueryClientProvider client={queryClient}>
        <ThemeProvider theme={getStyledComponentsTheme('light')}>
          <DialogTorrentDetailsContent torrent={torrent} closeDialog={jest.fn()} />
        </ThemeProvider>
      </QueryClientProvider>,
      container,
    )
  })

const button = (text, root = container) => [...root.querySelectorAll('button')].find(el => el.textContent === text)
const click = element =>
  act(async () => {
    Simulate.click(element)
  })

beforeEach(() => {
  mockCache = { Capacity: 64 * 1024 * 1024, Filled: 0 }
  queryClient = new QueryClient()
  axios.post.mockReset().mockResolvedValue({})
  container = document.createElement('div')
  document.body.appendChild(container)
})

afterEach(() => {
  act(() => {
    ReactDOM.unmountComponentAtNode(container)
  })
  queryClient.clear()
  container.remove()
})

test('the torrent-level button starts caching without a file index', async () => {
  render()
  await click(button('CacheTorrent.button'))
  expect(axios.post).toHaveBeenCalledWith(cacheHost(), { action: 'preload', hash: torrent.hash })
})

test('the all-files tree can cache a non-playable file by ID', async () => {
  render()
  await click(button('AllFiles'))

  const [directory, file] = container.querySelectorAll('[role="treeitem"]')
  expect(directory.querySelector('[aria-label="CacheTorrent.button"]')).toBeNull()
  await click(file.querySelector('[aria-label="CacheTorrent.button"]'))
  expect(axios.post).toHaveBeenCalledWith(cacheHost(), { action: 'preload', hash: torrent.hash, index: 21 })
})

test('clearing an active disk cache requires confirmation', async () => {
  mockCache.ManualCache = { Running: true, Cached: 10 }
  render()
  const clear = button('CacheTorrent.clear')
  const request = [cacheHost(), { action: 'clear', hash: torrent.hash }]
  expect(clear.disabled).toBe(false)

  await click(clear)
  expect(axios.post).not.toHaveBeenCalledWith(...request)
  await click(button('Cancel', document.querySelector('[role="dialog"]')))
  expect(axios.post).not.toHaveBeenCalledWith(...request)

  await click(clear)
  await click(button('OK', document.querySelector('[role="dialog"]')))
  expect(axios.post).toHaveBeenCalledWith(...request)
})
