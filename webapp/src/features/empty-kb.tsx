import { ArrowRight } from 'lucide-react'
import { navigate } from '../lib/router'
import { Button } from '../components/button'
import { Empty } from '../components/panel'
import { useSession } from '../lib/session'

/** 外部查询无需发布本地文件。点击只切换查法，提交后才发送问题。 */
export function EmptyKb({ kb, external, onSelectExternal }: { kb: string; external?: boolean; onSelectExternal?: () => void }) {
  const { may } = useSession()
  const canManage = may('maintainer')
  if (external) {
    return (
      <Empty
        mark
        title={onSelectExternal ? '本库暂无已发布文件，可以查询外部服务' : '可以直接查询外部服务'}
        action={onSelectExternal && <Button variant="outline" size="sm" onClick={onSelectExternal}>查询外部服务<ArrowRight /></Button>}
      >
        {onSelectExternal ? '切换查法后，输入问题并提交。无需导入资料或构建索引。' : '提交后会把问题发送到本库已登记的外部服务。'}
      </Empty>
    )
  }
  return (
    <Empty
      mark
      title={kb ? `知识库 ${kb} 还没有可检索的文件` : '当前知识库还没有可检索的文件'}
      action={canManage && (
        <Button variant="outline" size="sm" onClick={() => navigate('/sources')}>
          去资料与来源
          <ArrowRight />
        </Button>
      )}
    >
      {canManage ? '登记来源并构建，或上传文件。' : '请联系知识库维护者添加资料。'}
    </Empty>
  )
}
