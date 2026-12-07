import { memo, useMemo } from 'react'
import { Button, IconButton } from '@material-ui/core'
import SaveOutlinedIcon from '@material-ui/icons/SaveOutlined'
import { useTranslation } from 'react-i18next'
import styled, { css, useTheme } from 'styled-components'

const fillStyle = css`
  && {
    position: relative;
    isolation: isolate;
    overflow: hidden;
  }

  ::before {
    content: '';
    position: absolute;
    inset: 0;
    z-index: -1;
    pointer-events: none;
    border-radius: inherit;
    background: rgba(36, 89, 211, 0.28);
    transform: scaleX(var(--file-cache-fill));
    transform-origin: left center;
    transition: transform 120ms linear;
  }

  .MuiButton-label,
  .MuiIconButton-label {
    gap: 5px;
  }

  .file-cache-percent {
    font-variant-numeric: tabular-nums;
    font-weight: 600;
    white-space: nowrap;
  }
`

const CacheButton = styled(Button).attrs({ variant: 'outlined', color: 'primary', size: 'small' })`
  ${fillStyle}
`

const CompactCacheButton = styled(IconButton).attrs({ size: 'small' })`
  ${fillStyle}

  && {
    width: 100%;
    min-height: 30px;
    padding: 3px 4px;
    border-radius: 4px;
    font-size: 0.75rem;
    line-height: 1;
  }

  && .MuiSvgIcon-root {
    font-size: 16px;
  }

  .MuiIconButton-label {
    flex-wrap: wrap;
    justify-content: center;
  }

  .file-cache-state {
    flex-basis: 100%;
    font-size: 0.65rem;
    overflow-wrap: anywhere;
  }
`

const FileCacheButton = ({ fileId, fileLength, cachedBytes = 0, onCacheFile, disabled, status, compact }) => {
  const { t, i18n } = useTranslation()
  const theme = useTheme()
  const language = i18n?.resolvedLanguage || i18n?.language
  const locale = language === 'ua' ? 'uk' : language
  const percentFormat = useMemo(() => new Intl.NumberFormat(locale, { style: 'percent' }), [locale])
  const verifiedBytes = Math.max(0, Math.min(cachedBytes, fileLength || 0))
  const progress = fileLength > 0 ? verifiedBytes / fileLength : 0
  const isComplete = fileLength > 0 && verifiedBytes === fileLength
  const percent = isComplete ? 100 : Math.min(99, Math.floor((verifiedBytes * 100) / (fileLength || 1)))
  const percentageLabel = percentFormat.format(percent / 100)
  const cacheLabel = t(isComplete ? 'CacheTorrent.cachedFile' : 'CacheTorrent.button')
  const label = [cacheLabel, status, percentageLabel].filter(Boolean).join(' · ')
  const caption = status || cacheLabel
  const ActionButton = compact ? CompactCacheButton : CacheButton
  const style = {
    '--file-cache-fill': progress,
    ...(disabled && {
      color: theme?.labels || '#303a4d',
      backgroundColor: theme?.app?.paperColor || '#eee',
    }),
  }

  return (
    <ActionButton
      style={style}
      title={label}
      aria-label={label}
      data-cache-index={fileId}
      disabled={disabled}
      onClick={() => onCacheFile(fileId)}
    >
      {!compact && caption}
      {compact && (status || isComplete ? <span className='file-cache-state'>{caption}</span> : <SaveOutlinedIcon />)}
      <span className='file-cache-percent'>{percentageLabel}</span>
    </ActionButton>
  )
}

export default memo(FileCacheButton)
