import React from 'react'
import { Modal as HeroModal } from '@heroui/react'
import { X } from 'lucide-react'

export type ModalSize = 'sm' | 'md' | 'lg' | 'xl' | '2xl' | '3xl'

interface ModalProps {
  isOpen: boolean
  onClose: () => void
  title: React.ReactNode
  children: React.ReactNode
  size?: ModalSize
}

const sizeMaxWidths: Record<ModalSize, string> = {
  sm: '24rem',
  md: '28rem',
  lg: '32rem',
  xl: '36rem',
  '2xl': '42rem',
  '3xl': '48rem',
}

/**
 * Controlled modal, ported from GitSeed (Apache-2.0). Wraps the HeroUI v3
 * compound Modal (Root/Backdrop/Container/Dialog) behind the simple
 * isOpen/onClose/title API.
 */
export const Modal: React.FC<ModalProps> = ({ isOpen, onClose, title, children, size = 'lg' }) => {
  if (!isOpen) return null

  const maxWidth = sizeMaxWidths[size]

  return (
    <HeroModal.Root isOpen={isOpen} onOpenChange={(open: boolean) => !open && onClose()}>
      <HeroModal.Backdrop className="fixed inset-0 bg-black/60 backdrop-blur-sm z-50 flex items-center justify-center p-4">
        <HeroModal.Container className="!w-full" size={size as never}>
          <HeroModal.Dialog
            style={{ width: `min(calc(100vw - 2rem), ${maxWidth})`, maxWidth }}
            className="!w-full relative bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-700/80 rounded-2xl shadow-2xl overflow-visible flex flex-col max-h-[90vh] !p-0"
          >
            <div className="flex items-center justify-between px-6 py-4 border-b border-zinc-200 dark:border-zinc-700/80 shrink-0">
              <HeroModal.Heading className="text-lg font-bold text-zinc-900 dark:text-zinc-100 flex-1 min-w-0 flex items-center gap-2 pr-4">
                {title}
              </HeroModal.Heading>
              <button
                type="button"
                onClick={onClose}
                className="shrink-0 p-1.5 rounded-lg text-zinc-400 hover:text-zinc-700 dark:hover:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 transition cursor-pointer"
                aria-label="Close modal"
              >
                <X size={18} />
              </button>
            </div>
            <div className="overflow-y-auto p-6 flex flex-col gap-4">
              {children}
            </div>
          </HeroModal.Dialog>
        </HeroModal.Container>
      </HeroModal.Backdrop>
    </HeroModal.Root>
  )
}
